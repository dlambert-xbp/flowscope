#!/usr/bin/env bash
# flowscope-rollout.sh — build, roll out and roll back FlowScope images on a
# docker compose host (the single-VM / appliance deployment).
#
#   flowscope-rollout.sh build    SRC_DIR TAG SERVICE...
#       Build flowscope-<service>:<TAG> from a source tree (e.g. a
#       `git archive` of the release). "web" builds the SPA image.
#   flowscope-rollout.sh deploy   TAG SERVICE...
#       Point each service's compose image at the TAG build and recreate
#       only those containers. The image they ran before is kept as
#       <repo>:rollback. If a container doesn't come up cleanly, the
#       services the rollout changed are reverted automatically.
#   flowscope-rollout.sh rollback SERVICE...
#       Put the <repo>:rollback images back, recreate the services and
#       check them as a rollout would.
#
# Environment:
#   COMPOSE_FILE  compose file of the running stack (default ./docker-compose.yml)
#   DOCKER        docker command (default "docker"; e.g. DOCKER="sudo docker")
#   SETTLE        seconds a recreated container must stay up (default 30)
#   ONESHOT_TIMEOUT  seconds a one-shot container (restart: "no", e.g. init)
#                 may run before it counts as failed (default 600)
#   CHECK_URLS    space-separated URLs that must answer 2xx after the rollout,
#                 e.g. "http://127.0.0.1/healthz http://127.0.0.1/api/summary"
#
# Only the named services are touched (--no-deps): ClickHouse and every
# other container keep running. Deploying ingest restarts its UDP
# listeners, so flows sent during the few seconds it takes are lost; the
# exporters' NetFlow v9 / IPFIX templates are re-learned from their next
# template refresh.
#
# If a release adds schema migrations, deploy "init" first: it runs the
# one-shot migration container and must exit 0 before the services that
# depend on the new schema are rolled out.
set -euo pipefail

DOCKER=${DOCKER:-docker}
COMPOSE_FILE=${COMPOSE_FILE:-./docker-compose.yml}
SETTLE=${SETTLE:-30}
ONESHOT_TIMEOUT=${ONESHOT_TIMEOUT:-600}
CHECK_URLS=${CHECK_URLS:-}
ROLLBACK_TAG=rollback

log() { echo "rollout: $*"; }
die() { echo "rollout: $*" >&2; exit 1; }

dc() { $DOCKER compose -f "$COMPOSE_FILE" --project-directory "$(dirname "$COMPOSE_FILE")" "$@"; }

# image_ref SERVICE prints the image reference the service runs, as the
# resolved compose config states it (e.g. flowscope-api:latest).
image_ref() {
	local cfg
	cfg=$(dc config 2>/dev/null) || die "cannot read the compose config (try: $DOCKER compose -f $COMPOSE_FILE config)"
	awk -v want="  $1:" '
		found { next }
		$0 == want { inside = 1; next }
		inside && (/^[^ ]/ || /^  [^ ]/) { found = 1; next }
		inside && /^    image: / { sub(/^    image: /, ""); gsub(/"/, ""); print; found = 1 }' <<<"$cfg"
}

# split_ref REF sets REPO and TAG_OF_REF (default "latest"). A ":" inside
# a registry host:port is not a tag separator.
split_ref() {
	local ref=$1 last=${1##*:}
	if [[ $ref == *:* && $last != */* ]]; then
		REPO=${ref%:*}
		TAG_OF_REF=$last
	else
		REPO=$ref
		TAG_OF_REF=latest
	fi
}

image_id() { $DOCKER image inspect -f '{{.Id}}' "$1" 2>/dev/null || true; }

build() {
	[ $# -ge 3 ] || die "usage: build SRC_DIR TAG SERVICE..."
	local src=$1 tag=$2 svc
	shift 2
	for svc in "$@"; do
		log "building flowscope-$svc:$tag"
		if [ "$svc" = web ]; then
			$DOCKER build -t "flowscope-web:$tag" "$src/web"
		else
			[ -f "$src/cmd/$svc/Dockerfile" ] || die "no $src/cmd/$svc/Dockerfile"
			$DOCKER build --build-arg VERSION="$tag" -f "$src/cmd/$svc/Dockerfile" -t "flowscope-$svc:$tag" "$src"
		fi
	done
}

# verify SERVICE=IMAGE_ID... waits SETTLE seconds, then requires every
# container to be running the expected image without having restarted
# (or, for one-shot services such as init, to have exited 0), and every
# CHECK_URLS entry to answer 2xx.
verify() {
	local pair svc want id running restarts health status code img u policy waited
	log "waiting ${SETTLE}s for the containers to settle"
	sleep "$SETTLE"
	for pair in "$@"; do
		svc=${pair%%=*}
		want=${pair#*=}
		id=$(dc ps -aq "$svc" | head -1)
		[ -n "$id" ] || { log "$svc: no container"; return 1; }
		policy=$($DOCKER inspect -f '{{.HostConfig.RestartPolicy.Name}}' "$id")
		if [ -z "$policy" ] || [ "$policy" = no ]; then
			# A one-shot container (init running migrations) is judged
			# on how it finished, so wait for it to finish.
			waited=$SETTLE
			while [ "$($DOCKER inspect -f '{{.State.Running}}' "$id")" = true ]; do
				if [ "$waited" -ge "$ONESHOT_TIMEOUT" ]; then
					log "$svc: one-shot container still running after ${waited}s"
					return 1
				fi
				sleep 5
				waited=$((waited + 5))
			done
		fi
		read -r running restarts health status code img < <($DOCKER inspect -f \
			'{{.State.Running}} {{.RestartCount}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}} {{.State.Status}} {{.State.ExitCode}} {{.Image}}' "$id")
		if [ "$img" != "$want" ]; then
			log "$svc: container runs ${img:7:12}, expected ${want:7:12}"
			return 1
		fi
		if [ "$running" = true ] && [ "$restarts" = 0 ] && { [ "$health" = none ] || [ "$health" = healthy ]; }; then
			log "$svc: up on ${img:7:12} (restarts=0, health=$health)"
		elif [ "$status" = exited ] && [ "$code" = 0 ] && [ "$restarts" = 0 ]; then
			log "$svc: completed on ${img:7:12} (one-shot, exit 0)"
		else
			log "$svc: unhealthy — running=$running status=$status exit=$code restarts=$restarts health=$health"
			$DOCKER logs --tail 30 "$id" >&2 || true
			return 1
		fi
	done
	for u in $CHECK_URLS; do
		if curl -fsS -o /dev/null --max-time 10 "$u"; then
			log "check ok: $u"
		else
			log "check failed: $u"
			return 1
		fi
	done
}

deploy() {
	[ $# -ge 2 ] || die "usage: deploy TAG SERVICE..."
	local tag=$1 svc ref new_id cur_id
	shift
	# revert: the services whose image this rollout replaced, and so the
	# ones a failed rollout puts back.
	local -a pairs=() refs=() revert=()
	# Resolve and check everything before changing anything.
	for svc in "$@"; do
		ref=$(image_ref "$svc")
		[ -n "$ref" ] || die "service '$svc' has no image in $COMPOSE_FILE"
		split_ref "$ref"
		new_id=$(image_id "$REPO:$tag")
		[ -n "$new_id" ] || die "$REPO:$tag not found — build it first"
		refs+=("$REPO $TAG_OF_REF")
		pairs+=("$svc=$new_id")
	done
	local i=0
	for svc in "$@"; do
		read -r REPO TAG_OF_REF <<<"${refs[$i]}"
		new_id=${pairs[$i]#*=}
		i=$((i + 1))
		cur_id=$(image_id "$REPO:$TAG_OF_REF")
		if [ "$cur_id" = "$new_id" ]; then
			log "$svc: already on $tag (${new_id:7:12})"
			continue
		fi
		if [ -n "$cur_id" ]; then
			$DOCKER tag "$REPO:$TAG_OF_REF" "$REPO:$ROLLBACK_TAG"
			revert+=("$svc")
			log "$svc: kept the current image ${cur_id:7:12} as $REPO:$ROLLBACK_TAG"
		else
			log "$svc: no current $REPO:$TAG_OF_REF image, so nothing to roll back to"
		fi
		$DOCKER tag "$REPO:$tag" "$REPO:$TAG_OF_REF"
		log "$svc: $REPO:$TAG_OF_REF -> $tag (${new_id:7:12})"
	done
	if ! dc up -d --no-deps --no-build "$@" || ! verify "${pairs[@]}"; then
		if [ ${#revert[@]} -eq 0 ]; then
			log "rollout failed — no service it changed can be rolled back"
		else
			log "rollout failed — rolling back: ${revert[*]}"
			if rollback "${revert[@]}"; then
				log "rolled back: ${revert[*]}"
			else
				log "ROLLBACK FAILED — check the containers by hand"
			fi
		fi
		exit 1
	fi
	log "deployed $tag: $*"
}

# rollback SERVICE... puts the <repo>:rollback images back, recreates the
# services and verifies them like a rollout.
rollback() {
	[ $# -ge 1 ] || die "usage: rollback SERVICE..."
	local svc ref id
	local -a refs=() pairs=()
	# Check every service first so a missing image can't leave the
	# stack half rolled back.
	for svc in "$@"; do
		ref=$(image_ref "$svc")
		[ -n "$ref" ] || die "service '$svc' has no image in $COMPOSE_FILE"
		split_ref "$ref"
		id=$(image_id "$REPO:$ROLLBACK_TAG")
		[ -n "$id" ] || die "$svc: no $REPO:$ROLLBACK_TAG image to roll back to"
		refs+=("$REPO $TAG_OF_REF")
		pairs+=("$svc=$id")
	done
	local i=0
	for svc in "$@"; do
		read -r REPO TAG_OF_REF <<<"${refs[$i]}"
		id=${pairs[$i]#*=}
		$DOCKER tag "$REPO:$ROLLBACK_TAG" "$REPO:$TAG_OF_REF"
		log "$svc: $REPO:$TAG_OF_REF -> $ROLLBACK_TAG (${id:7:12})"
		i=$((i + 1))
	done
	dc up -d --no-deps --no-build "$@" && verify "${pairs[@]}"
}

cmd=${1:-}
[ -n "$cmd" ] || die "usage: $0 build|deploy|rollback ... (see the header of this script)"
shift
case $cmd in
build) build "$@" ;;
deploy) deploy "$@" ;;
rollback) rollback "$@" ;;
*) die "unknown command '$cmd' (build|deploy|rollback)" ;;
esac
