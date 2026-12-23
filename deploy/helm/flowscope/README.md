# FlowScope Helm chart

Deploys the FlowScope services onto Kubernetes. ClickHouse is **not** part of
the chart: point `global.clickhouseDSN` at a ClickHouse you run yourself (for
example the VM from [`deploy/infra/`](../../infra)).

> The chart renders and lints in CI. The kind smoke test below is written from
> the manifests and has not yet been run end to end; treat a first install as a
> test and report what you find on
> [#79](https://github.com/dlambert-xbp/flowscope/issues/79).

## What it creates

| Component | Workload | Services | Notes |
|---|---|---|---|
| `init` | pre-install / pre-upgrade Job, and an init container on every Go service | none | Schema migrations and retention TTLs |
| `ingest` | Deployment, 2 replicas, PodDisruptionBudget | `-ingest` (UDP `LoadBalancer`: 2055, 6343, 4739, and 514 for device syslog), `-ingest-metrics` (ClusterIP 9100), `-ingest-ring` (headless, TCP 9110: the hot ring the api's live tail reads from every replica) | See [Flow ingest and the load balancer](#flow-ingest-and-the-load-balancer) |
| `api` | Deployment, HorizontalPodAutoscaler (2 to 6 replicas on CPU), PodDisruptionBudget | `-api` (ClusterIP 8080, also serves `/metrics`) | |
| `alert` | Deployment, 1 replica | `-alert-metrics` (ClusterIP 9101) | Leader-elected through a ClickHouse lease; no HPA |
| `snmp` | Deployment, 1 replica | `-snmp-metrics` (ClusterIP 9102) | Must stay at 1 replica, see below |
| `web` | Deployment, 2 replicas, ConfigMap with the nginx site config | `-web` (ClusterIP 80) | Proxies `/api`, `/auth`, `/healthz`, `/healthcheck`, `/metrics` to `-api`. Point an ingress or load balancer health probe at `/healthcheck` |

Service names are prefixed with the release's full name: a release called
`flowscope` gets `flowscope-api`, `flowscope-web` and so on.

The chart creates no Ingress. Terminate TLS in front of the `-web` Service with
your own ingress controller or gateway.

## Before you install

1. **Images.** The chart expects `flowscope-init`, `flowscope-api`,
   `flowscope-ingest`, `flowscope-alert`, `flowscope-snmp` and `flowscope-web`
   at `image.tag`, under `global.imageRegistry` if you set one. CI builds the
   five Go images; the `web` image is not built in CI yet
   ([#82](https://github.com/dlambert-xbp/flowscope/issues/82)), so build and
   push it yourself from [`web/`](../../../web).
2. **ClickHouse** reachable at `global.clickhouseDSN`. The `init` Job runs as a
   pre-install hook, so `helm install` fails if ClickHouse is not up.
3. **The SNMP master key.** `api`, `alert` and `snmp` all read it, and it must
   resolve to the same value on all three and stay the same across restarts.
   With the default `secrets.backend: env` the pods will not start until this
   Secret exists:

   ```bash
   kubectl create secret generic flowscope-snmp \
     --from-literal=master="$(openssl rand -base64 32)"
   ```

Secret values never go in a values file. The chart only takes the *names* of
Secrets or Key Vault references:

| Setting | Purpose |
|---|---|
| `secrets.backend`, `secrets.snmpMasterRef` | Where the SNMP master key comes from: a K8s Secret as an env var (`env`), a mounted Secret (`file`) or Azure Key Vault through Workload Identity (`kv`). Set both together; the comments in [`values.yaml`](values.yaml) give the ref format for each backend. |
| `api.auth.mode` | `required` (default) or `open`, pushed into `FLOWSCOPE_AUTH_MODE`. With `required` the api refuses to start until a credential source exists: the shared token below, a session key, or an active API token. |
| `api.authToken.secretName` / `.secretKey` | K8s Secret holding the shared `X-Auth-Token`; wired into `FLOWSCOPE_AUTH_TOKEN` and read through `FLOWSCOPE_AUTH_TOKEN_REF=env:FLOWSCOPE_AUTH_TOKEN`. Empty (the default) leaves both unset. |
| `api.auth.tokenRef` | Another source for the shared token (`file:` / `kv:` ref), pushed into `FLOWSCOPE_AUTH_TOKEN_REF`; takes precedence over the Secret wiring above. |
| `api.sessionKey.ref`, `.secretName` / `.secretKey` | OIDC session signing key (`FLOWSCOPE_SESSION_KEY_REF`). Empty (the default) leaves OIDC sign-in off. |

## Things to know

### Flow ingest and the load balancer

NetFlow v9 and IPFIX templates are cached per ingest replica, so an exporter's
packets need to keep arriving at the same pod.

- `externalTrafficPolicy: Local` (the default) keeps the exporter's source
  address, which is how NetFlow exporters are identified. It also means the
  load balancer only sends to nodes that run an ingest pod.
- The load balancer hashes an exporter's packets to a node, and kube-proxy keeps
  them on one pod on that node while its UDP connection-tracking entry is alive.
- That is not a permanent pin. After an idle gap, a pod restart, a node drain or
  a change in `ingest.replicaCount`, an exporter can move to a replica that has
  not seen its templates. Its data records are then dropped and counted in
  `flowscope_template_cache_misses_total` until the exporter resends templates.
  This is why ingest has a PodDisruptionBudget but no autoscaler.
- `ingest.service.sessionAffinity: ClientIP` asks kube-proxy to pin by exporter
  address instead. It is off by default and untested with this chart.
- `ingest.service.loadBalancerSourceRanges` restricts who may send flows, and
  syslog: both arrive through this Service.
- Ingest asks for an 8 MiB UDP receive buffer per listener; the limit
  (`net.core.rmem_max`) is a node setting, not something the chart can raise.

### Device syslog

Devices send syslog to UDP 514 on the same load balancer address they send
flows to. The Service maps 514 (`ingest.syslog.servicePort`) to the port the
container listens on, 5514 (`ingest.syslog.containerPort`): the ingest image
runs as a non-root user and cannot bind a port below 1024, and a listener that
cannot bind stops the whole pod, flows included. Leave the container port
above 1024.

- Messages are stored under their UDP source address, so `externalTrafficPolicy:
  Local` matters here for the same reason it does for flows. A device must send
  syslog from the address its flows are stored under (for sFlow, its agent
  address), or its messages sit under another address and do not show on its
  Logs tab.
- `ingest.syslog.ratePerSender` (default 20) is the messages per second accepted
  from one sender, per ingest replica, with bursts of ten times that. The rest
  are dropped and counted in `flowscope_syslog_dropped_total`. `0` turns the
  limit off.
- `ingest.syslog.enabled: false` sets `FLOWSCOPE_SYSLOG_ADDR=off` and removes
  the port from the pod and the Service.
- UDP only. A device that can only send syslog over TCP or TLS is not supported.

### snmp runs as one replica

The scheduler keeps its in-flight and last-walk state in process memory and
holds no leader lease, so a second replica would walk every device a second
time. Leave `snmp.replicaCount` at 1 and raise `FLOWSCOPE_SNMP_WORKERS` under
`snmp.env` to walk more devices in parallel. The Deployment uses the `Recreate`
strategy so an upgrade never runs two schedulers at once.

### alert is a leader-elected singleton

Only the replica holding the ClickHouse lease evaluates rules and sends
webhooks. `alert.replicaCount: 2` gives a warm standby; more replicas do not add
capacity, which is why there is no autoscaler for it.

### web and the api Service

The nginx config baked into the `web` image is written for Docker Compose: it
looks the api up through Docker's embedded DNS and proxies to the host name
`api`, neither of which works in a pod. The image has no template or
environment hook for changing that, so the chart mounts its own
`default.conf` from a ConfigMap, pointing at `<release>-api` on
`api.service.port`. If you change the locations in
[`web/nginx.conf`](../../../web/nginx.conf), change
[`templates/web-configmap.yaml`](templates/web-configmap.yaml) too.

### api autoscaling

The HorizontalPodAutoscaler needs metrics-server. Without it the HPA still
holds `api.autoscaling.minReplicas` but cannot scale up. Set
`api.autoscaling.enabled=false` to use the fixed `api.replicaCount` instead.

With autoscaling on, the api Deployment is rendered without `replicas` so the
HPA owns the count. The first `helm upgrade` that takes a release from a
rendered `replicas` to none (a release installed before the chart had the HPA,
or one switching `api.autoscaling.enabled` from `false` to `true`) removes the
field, and Kubernetes then defaults the Deployment to 1 replica until the HPA
raises it back to `minReplicas`. Expect api to run on a single pod for a short
time during that one upgrade; the PodDisruptionBudget does not prevent it,
because this is a scale-down and not an eviction.

## Smoke test

Static checks, the same ones CI runs
([`ci-helm`](../../../.github/workflows/ci-helm.yml)):

```bash
helm lint deploy/helm/flowscope
helm template flowscope deploy/helm/flowscope > /tmp/rendered.yaml
```

On a local [kind](https://kind.sigs.k8s.io/) cluster, from the repository
root. Needs Docker, kind, kubectl and helm.

```bash
kind create cluster --name flowscope

# 1. Build the images at the chart's default tag and load them into kind.
for s in init api ingest alert snmp; do
  docker build -f "cmd/$s/Dockerfile" -t "flowscope-$s:0.1.0" .
done
docker build -t flowscope-web:0.1.0 web
for s in init api ingest alert snmp web; do
  kind load docker-image --name flowscope "flowscope-$s:0.1.0"
done

# 2. A throwaway ClickHouse named `clickhouse`, with the same dev user
#    Docker Compose uses. The chart's default DSN points at it.
kubectl create configmap clickhouse-users \
  --from-file=deploy/clickhouse/users.d/flowscope.xml
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: clickhouse
  labels:
    app: clickhouse
spec:
  containers:
    - name: clickhouse
      image: clickhouse/clickhouse-server:24.10
      env:
        - name: CLICKHOUSE_DB
          value: flowscope
      ports:
        - containerPort: 9000
      volumeMounts:
        - name: users
          mountPath: /etc/clickhouse-server/users.d
          readOnly: true
  volumes:
    - name: users
      configMap:
        name: clickhouse-users
---
apiVersion: v1
kind: Service
metadata:
  name: clickhouse
spec:
  selector:
    app: clickhouse
  ports:
    - port: 9000
EOF
kubectl wait --for=condition=Ready pod/clickhouse --timeout=180s
until kubectl exec clickhouse -- clickhouse-client \
    --user flowscope --password flowscope --query 'SELECT 1'; do sleep 2; done

# 3. The SNMP master key Secret (see "Before you install").
kubectl create secret generic flowscope-snmp \
  --from-literal=master="$(openssl rand -base64 32)"

# 4. Install. kind has no cloud load balancer, so a LoadBalancer
#    Service never gets an address and --wait would time out on it;
#    NodePort is enough to prove the pods come up.
#    api.auth.mode=open because this throwaway cluster has no API
#    credential; with the default (required) the api refuses to start.
helm install flowscope deploy/helm/flowscope \
  --set ingest.service.type=NodePort --set api.auth.mode=open \
  --wait --timeout 5m

# 5. Check.
kubectl get pods,svc,pdb,hpa
kubectl port-forward svc/flowscope-web 8081:80 &
curl -fsS http://127.0.0.1:8081/healthz        # answered by api, through web
curl -fsS http://127.0.0.1:8081/healthcheck    # the same, at the path for an ingress probe
curl -fsS http://127.0.0.1:8081/ | head -n 5   # the SPA's index.html

kind delete cluster --name flowscope
```

Expect every pod `Running` and ready: two `api`, two `ingest`, two `web`, one
`alert`, one `snmp`. `kubectl get hpa` shows the CPU target as `<unknown>`
because kind ships without metrics-server.

On AKS the differences are: push the images to a registry and set
`global.imageRegistry`, point `global.clickhouseDSN` at your ClickHouse, keep
the default `ingest.service.type: LoadBalancer`, and choose a `secrets.backend`.
