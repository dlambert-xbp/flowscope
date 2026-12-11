#!/usr/bin/env bash
# flowscope-rollout_test.sh — tests flowscope-rollout.sh against a stub
# docker that models images, tags and compose containers. No Docker
# needed: bash deploy/compose/flowscope-rollout_test.sh
set -u

HERE=$(cd "$(dirname "$0")" && pwd)
SCRIPT=$HERE/flowscope-rollout.sh
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT

# ---- stub docker -------------------------------------------------------
# State in $T/st: "tags" (one "REF IMAGE_ID" per line); per service the
# current container id in cid-SVC; per container its image (img-CID),
# restart count (rc-CID) and service (svc-CID); the global flags (-f,
# --project-directory) of every compose call, one line each, in
# compose-flags.
# Knobs: STUB_BAD_IMG (containers of this image crash-loop),
# STUB_RESTART_DURING (service whose container restarts once during the
# rollout), STUB_INIT_RUNNING (init never exits), STUB_UP_FAIL,
# STUB_CONFIG_FAIL.
cat >"$T/docker" <<'STUB'
#!/usr/bin/env bash
S=$STUB_DIR
get() { awk -v k="$1" '$1==k{print $2; f=1} END{exit !f}' "$S/tags"; }
settag() { { grep -v "^$1 " "$S/tags" || true; echo "$1 $2"; } >"$S/tags.new"; mv "$S/tags.new" "$S/tags"; }
ref_of() { case $1 in api) echo flowscope-api:latest ;; init) echo flowscope-init:latest ;; web) echo registry.local:5000/flowscope-web:latest ;; esac; }
img_of() { case $1 in sha256:*) echo "$1" ;; *) get "$1" ;; esac; }
case $1 in
compose)
	shift
	flags=
	while [ $# -gt 0 ]; do case $1 in -f | --project-directory) flags="$flags $1 $2"; shift 2 ;; *) break ;; esac; done
	echo "${flags# }" >>"$S/compose-flags"
	sub=$1
	shift
	case $sub in
	config)
		[ -n "${STUB_CONFIG_FAIL:-}" ] && exit 1
		printf 'name: flowscope\nservices:\n  api:\n    environment:\n      X: "1"\n    image: flowscope-api:latest\n    restart: unless-stopped\n  init:\n    image: flowscope-init:latest\n    restart: "no"\n  web:\n    image: "registry.local:5000/flowscope-web:latest"\nnetworks:\n  default:\n    name: x\n'
		;;
	up)
		[ -n "${STUB_UP_FAIL:-}" ] && { echo "stub: up failed" >&2; exit 1; }
		for a in "$@"; do
			case $a in -*) continue ;; esac
			want=$(get "$(ref_of "$a")")
			cid=$(cat "$S/cid-$a" 2>/dev/null)
			if [ -z "$cid" ] || [ "$(cat "$S/img-$cid")" != "$want" ]; then
				n=$(($(cat "$S/seq" 2>/dev/null || echo 0) + 1))
				echo $n >"$S/seq"
				cid=c$n-$a
				echo "$cid" >"$S/cid-$a"
				echo "$want" >"$S/img-$cid"
				echo 0 >"$S/rc-$cid"
				[ -n "${STUB_BAD_IMG:-}" ] && [ "$want" = "$STUB_BAD_IMG" ] && echo 3 >"$S/rc-$cid"
				echo "up $a recreate ${want:7:4}" >>"$S/log"
			else
				echo "up $a keep ${want:7:4}" >>"$S/log"
			fi
			if [ "${STUB_RESTART_DURING:-}" = "$a" ]; then
				echo $(($(cat "$S/rc-$cid") + 1)) >"$S/rc-$cid"
			fi
		done
		;;
	ps) for a in "$@"; do case $a in -*) ;; *) [ -f "$S/cid-$a" ] && cat "$S/cid-$a" ;; esac; done ;;
	esac
	;;
image) get "$5" || exit 1 ;;
tag)
	id=$(img_of "$2") || exit 1
	settag "$3" "$id"
	echo "tag $3 ${id:7:4}" >>"$S/log"
	;;
inspect)
	fmt=$3 c=$4
	svc=${c#c*-}
	img=$(cat "$S/img-$c") rc=$(cat "$S/rc-$c")
	case $fmt in
	'{{.Image}}') echo "$img" ;;
	'{{.RestartCount}}') echo "$rc" ;;
	*RestartPolicy*) [ "$svc" = init ] && echo no || echo unless-stopped ;;
	'{{.State.Running}}') [ -n "${STUB_INIT_RUNNING:-}" ] && echo true || echo false ;;
	*)
		if [ -n "${STUB_BAD_IMG:-}" ] && [ "$img" = "$STUB_BAD_IMG" ]; then
			echo "false $rc none restarting 1 $img"
		elif [ "$svc" = init ]; then
			if [ -n "${STUB_INIT_RUNNING:-}" ]; then echo "true $rc none running 0 $img"; else echo "false $rc none exited 0 $img"; fi
		else
			echo "true $rc none running 0 $img"
		fi
		;;
	esac
	;;
logs) echo "(stub logs)" ;;
*) echo "stub: unexpected $*" >&2; exit 2 ;;
esac
STUB
chmod +x "$T/docker"

# ---- harness -----------------------------------------------------------
id() { printf 'sha256:%s%060d' "$1" 0; }
A0=$(id a000) A2=$(id a222) AX=$(id a999) I0=$(id i000) I2=$(id i222) W0=$(id w000) W2=$(id w222)
fail=0 out=

# reset TAG_LINE... sets the image tags; containers are added with mkc.
reset() {
	rm -rf "$T/st"
	mkdir "$T/st"
	printf '%s\n' "$@" >"$T/st/tags"
	: >"$T/st/log"
}
# mkc SERVICE IMAGE [RESTARTS] gives SERVICE a running container.
mkc() {
	local n
	n=$(($(cat "$T/st/seq" 2>/dev/null || echo 0) + 1))
	echo $n >"$T/st/seq"
	echo "c$n-$1" >"$T/st/cid-$1"
	echo "$2" >"$T/st/img-c$n-$1"
	echo "${3:-0}" >"$T/st/rc-c$n-$1"
}
run() {
	local name=$1 want=$2
	shift 2
	out=$(SETTLE=0 COMPOSE_FILE=${RUN_COMPOSE_FILE:-/x/docker-compose.yml} DOCKER=${RUN_DOCKER:-$T/docker} STUB_DIR=$T/st bash "$SCRIPT" "$@" 2>&1)
	local rc=$?
	if [ "$rc" != "$want" ]; then
		echo "FAIL $name: exit $rc, want $want"
		echo "$out" | sed 's/^/    | /'
		fail=1
	else
		echo "ok   $name"
	fi
}
tagis() {
	local got
	got=$(awk -v k="$1" '$1==k{print $2}' "$T/st/tags")
	if [ "$got" != "$2" ]; then
		echo "FAIL   tag $1 = ${got:7:4}, want ${2:7:4}"
		fail=1
	fi
}
runs() { # runs SERVICE IMAGE: the service's container runs IMAGE
	local got
	got=$(cat "$T/st/img-$(cat "$T/st/cid-$1")")
	if [ "$got" != "$2" ]; then
		echo "FAIL   $1 runs ${got:7:4}, want ${2:7:4}"
		fail=1
	fi
}
outhas() {
	if ! echo "$out" | grep -qF -- "$1"; then
		echo "FAIL   output lacks: $1"
		echo "$out" | sed 's/^/    | /'
		fail=1
	fi
}
nochange() {
	if [ -s "$T/st/log" ]; then
		echo "FAIL   changed something:"
		sed 's/^/    | /' "$T/st/log"
		fail=1
	fi
}
flagsare() { # flagsare FLAGS: every compose call got exactly these global flags
	local got
	got=$(sort -u "$T/st/compose-flags" 2>/dev/null)
	if [ "$got" != "$1" ]; then
		echo "FAIL   compose flags, want: $1"
		echo "$got" | sed 's/^/    | /'
		fail=1
	fi
}

# ---- cases -------------------------------------------------------------
reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2" "flowscope-init:latest $I0" "flowscope-init:v2 $I2"
mkc api "$A0"; mkc init "$I0"
run happy-path 0 deploy v2 api init
tagis flowscope-api:latest "$A2"; tagis flowscope-api:rollback "$A0"; tagis flowscope-init:rollback "$I0"
runs api "$A2"; runs init "$I2"; outhas "init: completed on"; outhas "deployed v2: api init"

reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2" "flowscope-init:latest $I0" "flowscope-init:v2 $I2"
mkc api "$A0"; mkc init "$I0"
STUB_BAD_IMG=$A2 run bad-image-rolled-back 1 deploy v2 api init
tagis flowscope-api:latest "$A0"; tagis flowscope-init:latest "$I0"; runs api "$A0"; runs init "$I0"
outhas "rolling back: api init"; outhas "rolled back: api init"; outhas "(stub logs)"

# api already runs v2 (stale :rollback from an older rollout); only init
# changes and fails: api must be left alone, not moved to the stale image.
reset "flowscope-api:latest $A2" "flowscope-api:rollback $AX" "flowscope-api:v2 $A2" "flowscope-init:latest $I0" "flowscope-init:v2 $I2"
mkc api "$A2"; mkc init "$I0"
STUB_BAD_IMG=$I2 run unchanged-service-left-alone 1 deploy v2 api init
tagis flowscope-api:latest "$A2"; tagis flowscope-api:rollback "$AX"; runs api "$A2"; runs init "$I0"
outhas "api: already running v2"; outhas "rolling back: init"

# A container the rollout leaves in place keeps the restarts it had.
reset "flowscope-api:latest $A2" "flowscope-api:v2 $A2" "flowscope-init:latest $I0" "flowscope-init:v2 $I2"
mkc api "$A2" 2; mkc init "$I0"
run old-restarts-on-untouched-container 0 deploy v2 api init
outhas "api: up on a2220000"; outhas "(restarts=2"

# ...but one that restarts during the rollout fails it.
reset "flowscope-api:latest $A2" "flowscope-api:v2 $A2" "flowscope-init:latest $I0" "flowscope-init:v2 $I2"
mkc api "$A2" 2; mkc init "$I0"
STUB_RESTART_DURING=api run restart-during-rollout 1 deploy v2 api init
outhas "restarts=3 (had 2)"; outhas "rolling back: init"; tagis flowscope-init:latest "$I0"

# An interrupted rollout left :latest on v2 while the container still
# runs v1: the rerun must still keep v1 as the rollback and use it.
reset "flowscope-api:latest $A2" "flowscope-api:rollback $AX" "flowscope-api:v2 $A2"
mkc api "$A0"
STUB_BAD_IMG=$A2 run interrupted-rollout-rerun 1 deploy v2 api
tagis flowscope-api:rollback "$A0"; tagis flowscope-api:latest "$A0"; runs api "$A0"
outhas "kept the image it runs, a0000000"; outhas "rolled back: api"

# `compose build` moved :latest to an image that never ran: the rollback
# image is what the container ran, not that build.
reset "flowscope-api:latest $AX" "flowscope-api:v2 $A2"
mkc api "$A0"
STUB_BAD_IMG=$A2 run unrun-build-not-used-as-rollback 1 deploy v2 api
tagis flowscope-api:rollback "$A0"; runs api "$A0"

reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2"
mkc api "$A0"
STUB_UP_FAIL=1 run compose-up-fails 1 deploy v2 api
tagis flowscope-api:latest "$A0"; outhas "ROLLBACK FAILED"

reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2"
mkc api "$A0"
STUB_CONFIG_FAIL=1 run compose-config-fails 1 deploy v2 api
nochange; outhas "cannot read the compose config"

reset "registry.local:5000/flowscope-web:latest $W0" "registry.local:5000/flowscope-web:v2 $W2"
mkc web "$W0"
run registry-host-port-ref 0 deploy v2 web
tagis registry.local:5000/flowscope-web:latest "$W2"; tagis registry.local:5000/flowscope-web:rollback "$W0"

reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2" "flowscope-init:latest $I0"
mkc api "$A0"; mkc init "$I0"
run missing-tag-changes-nothing 1 deploy v2 api init
nochange; outhas "flowscope-init:v2 not found"

reset "flowscope-init:latest $I0" "flowscope-init:v2 $I2"
mkc init "$I0"
STUB_INIT_RUNNING=1 ONESHOT_TIMEOUT=0 run oneshot-timeout 1 deploy v2 init
tagis flowscope-init:latest "$I0"; outhas "one-shot container still running"

reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2"
mkc api "$A0"
CHECK_URLS=http://127.0.0.1:1/ run url-check-fails 1 deploy v2 api
tagis flowscope-api:latest "$A0"; outhas "check failed: http://127.0.0.1:1/"

reset "flowscope-api:latest $A2" "flowscope-api:v2 $A2"
mkc api "$A2"
run redeploy-same-tag 0 deploy v2 api
outhas "api: already running v2"; tagis flowscope-api:rollback ""

reset "flowscope-api:latest $A2" "flowscope-api:rollback $A0"
mkc api "$A2" 4
run manual-rollback 0 rollback api
tagis flowscope-api:latest "$A0"; runs api "$A0"

reset "flowscope-api:latest $A2"
mkc api "$A2"
run rollback-without-image 1 rollback api
nochange; outhas "no flowscope-api:rollback image"

reset "flowscope-api:latest $A0"
run unknown-service 1 deploy v2 nosuch
outhas "service 'nosuch' has no image"

reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2"
run first-deploy-without-container 0 deploy v2 api
tagis flowscope-api:latest "$A2"; tagis flowscope-api:rollback "$A0"; runs api "$A2"

# One compose file: every call names it and runs in its directory.
reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2"
mkc api "$A0"
run compose-single-file 0 deploy v2 api
flagsare "-f /x/docker-compose.yml --project-directory /x"

# A host's override file (e.g. extra published ports) reaches every
# compose call, the rollback's included, so no recreate drops it. The
# override's path sorts before the base's, so a parser that sorted the
# list would fail here.
reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2"
mkc api "$A0"
RUN_COMPOSE_FILE=/x/docker-compose.yml:/a/ports.yml STUB_BAD_IMG=$A2 run compose-override-file 1 deploy v2 api
flagsare "-f /x/docker-compose.yml -f /a/ports.yml --project-directory /x"
outhas "compose files: /x/docker-compose.yml /a/ports.yml"; outhas "rolled back: api"; runs api "$A0"

# Files keep their order and any spaces in their paths; empty entries
# (a stray ':') are skipped.
reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2"
mkc api "$A0"
RUN_COMPOSE_FILE=":/x/docker-compose.yml::/a/ports.yml:/y/my extra.yml:" run compose-files-in-order 0 deploy v2 api
flagsare "-f /x/docker-compose.yml -f /a/ports.yml -f /y/my extra.yml --project-directory /x"

# A docker command of several words (DOCKER="sudo docker") still runs.
reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2"
mkc api "$A0"
RUN_DOCKER="env $T/docker" run docker-command-words 0 deploy v2 api
flagsare "-f /x/docker-compose.yml --project-directory /x"; runs api "$A2"

# A list that names no file, or that holds a newline, changes nothing.
reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2"
mkc api "$A0"
RUN_COMPOSE_FILE=: run compose-no-file 1 deploy v2 api
nochange; outhas "COMPOSE_FILE names no compose file"

reset "flowscope-api:latest $A0" "flowscope-api:v2 $A2"
mkc api "$A0"
RUN_COMPOSE_FILE=$'/x/docker-compose.yml\n/a/ports.yml' run compose-newline 1 deploy v2 api
nochange; outhas "COMPOSE_FILE must not contain a newline"

if [ "$fail" = 0 ]; then
	echo "PASS"
else
	echo "FAILED"
fi
exit "$fail"
