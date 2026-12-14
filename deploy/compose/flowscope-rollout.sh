#!/usr/bin/env bash
# flowscope-rollout.sh — build, roll out and roll back FlowScope images on a
# docker compose host (the single-VM / appliance deployment).
#
#   flowscope-rollout.sh build    SRC_DIR TAG SERVICE...
#       Build flowscope-<service>:<TAG> from a source tree (e.g. a
#       `git archive` of the release). "web" builds the SPA image.
#   flowscope-rollout.sh deploy   TAG SERVICE...
#       Point each service's compose image at the TAG build and recreate
#       only those containers. The image each container ran before is
#       kept as <repo>:rollback. If a container doesn't come up cleanly, the
#       services the rollout changed are reverted automatically. Only
#       images are reverted: a failure caused by a compose-file change
#       (such as a newly published port) comes back with the old image.
#   flowscope-rollout.sh rollback SERVICE...
#       Put the <repo>:rollback images back, recreate the services and
#       check them as a rollout would.
#
# Environment:
#   COMPOSE_FILE  compose file of the running stack (default ./docker-compose.yml).
#                 Several files may be named, separated by ':', as for docker
#                 compose itself: later files add to or override earlier ones
#                 (e.g. a host's extra published ports; list entries such as
#                 ports are added, not replaced), every compose call gets all
#                 of them, and the project directory is the first file's.
#                 Relative paths in every file, and .env, resolve against
#                 that directory. Once a container has been created from an
#                 override file, every later compose run for it must name
#                 that file too, or compose recreates it without the file.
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
# depend on the new schema are rolled out. Roll those out straight
# after it: a service still on the old image can fail its writes against
# the new schema until it is replaced (migration 000029 does this to
# snmp).
#
# deploy changes images only; it never updates the compose file on the
# host. If a release needs a new compose setting, edit the host's
# compose file BEFORE deploying the image. One such release: the api
# now defaults to FLOWSCOPE_AUTH_MODE=required and exits at startup
# when no credential source exists (no FLOWSCOPE_AUTH_TOKEN_REF, no
# FLOWSCOPE_SESSION_KEY_REF, no active API token). A host that runs
# without any of those must first give the api service either a
# credential or FLOWSCOPE_AUTH_MODE: "open" (as the repo's
# docker-compose.yml does); otherwise the api rollout fails and is
# reverted to the previous image.
#
# Tests (stub docker, no daemon needed): bash flowscope-rollout_test.sh
set -euo pipefail

DOCKER=${DOCKER:-docker}
COMPOSE_FILE=${COMPOSE_FILE:-./docker-compose.yml}
SETTLE=${SETTLE:-30}
ONESHOT_TIMEOUT=${ONESHOT_TIMEOUT:-600}
CHECK_URLS=${CHECK_URLS:-}
ROLLBACK_TAG=rollback

log() { echo "rollout: $*"; }
die() { echo "rollout: $*" >&2; exit 1; }

# COMPOSE_FILES: the files COMPOSE_FILE names, in order. read stops at a
# newline, so one would silently drop every file after it.
case $COMPOSE_FILE in *$'\n'*) die "COMPOSE_FILE must not contain a newline" ;; esac
COMPOSE_FILES=() COMPOSE_ARGS=()
IFS=: read -r -a compose_entries <<<"$COMPOSE_FILE"
for compose_entry in "${compose_entries[@]}"; do
	if [ -n "$compose_entry" ]; then
		COMPOSE_FILES+=("$compose_entry")
		COMPOSE_ARGS+=(-f "$compose_entry")
	fi
done
[ ${#COMPOSE_FILES[@]} -gt 0 ] || die "COMPOSE_FILE names no compose file"
COMPOSE_DIR=$(dirname "${COMPOSE_FILES[0]}")

dc() { $DOCKER compose "${COMPOSE_ARGS[@]}" --project-directory "$COMPOSE_DIR" "$@"; }

# image_ref SERVICE prints the image reference the service runs, as the
# resolved compose config states it (e.g. flowscope-api:latest).
image_ref() {
	local cfg shown
	printf -v shown ' %q' "${COMPOSE_ARGS[@]}"
	cfg=$(dc config 2>/dev/null) || die "cannot read the compose config (try: $DOCKER compose$shown config)"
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

# running_image SERVICE prints the ID of the image the service's
# container runs (or last ran, for an exited one-shot such as init), or
# nothing when the service has no container.
running_image() {
	local cid
	cid=$(dc ps -aq "$1" | head -1)
	if [ -n "$cid" ]; then
		$DOCKER inspect -f '{{.Image}}' "$cid"
	fi
}

# baseline SERVICE prints "CONTAINER_ID RESTART_COUNT" for the service's
# container ("- 0" when it has none). Taken before `compose up`, it lets
# verify tell a container the rollout left alone, whose earlier restarts
# are history, from one that restarted during the rollout.
baseline() {
	local cid
	cid=$(dc ps -aq "$1" | head -1)
	if [ -n "$cid" ]; then
		echo "$cid $($DOCKER inspect -f '{{.RestartCount}}' "$cid")"
	else
		echo "- 0"
	fi
}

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

# verify SERVICE|IMAGE_ID|PREV_CONTAINER|PREV_RESTARTS... waits SETTLE
# seconds, then requires every service's container to run IMAGE_ID
# without having restarted during the rollout (a container the rollout
# left in place keeps the restart count it had; a new one must have
# none) or, for a one-shot service such as init, to have exited 0; and
# every CHECK_URLS entry to answer 2xx.
verify() {
	local entry svc want prev_cid prev_restarts allowed id running restarts health status code img u policy waited
	log "waiting ${SETTLE}s for the containers to settle"
	sleep "$SETTLE"
	for entry in "$@"; do
		IFS='|' read -r svc want prev_cid prev_restarts <<<"$entry"
		id=$(dc ps -aq "$svc" | head -1)
		[ -n "$id" ] || { log "$svc: no container"; return 1; }
		allowed=0
		if [ "$id" = "$prev_cid" ]; then
			allowed=$prev_restarts
		fi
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
		if [ "$running" = true ] && [ "$restarts" -le "$allowed" ] && { [ "$health" = none ] || [ "$health" = healthy ]; }; then
			log "$svc: up on ${img:7:12} (restarts=$restarts, health=$health)"
		elif [ "$status" = exited ] && [ "$code" = 0 ] && [ "$restarts" -le "$allowed" ]; then
			log "$svc: completed on ${img:7:12} (one-shot, exit 0)"
		else
			log "$svc: unhealthy — running=$running status=$status exit=$code restarts=$restarts (had $allowed) health=$health"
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
	local tag=$1 svc ref new_id cur_id base
	shift
	# revert: the services whose image this rollout replaces, and so the
	# ones a failed rollout puts back. checks: what verify judges each
	# service by.
	local -a refs=() news=() curs=() checks=() revert=()
	# Resolve and check everything before changing anything.
	for svc in "$@"; do
		ref=$(image_ref "$svc")
		[ -n "$ref" ] || die "service '$svc' has no image in ${COMPOSE_FILES[*]}"
		split_ref "$ref"
		new_id=$(image_id "$REPO:$tag")
		[ -n "$new_id" ] || die "$REPO:$tag not found — build it first"
		# Judge "already on the tag", and pick the rollback image, by what
		# the container actually runs: the compose tag can name an image
		# that never ran (an interrupted rollout, a `compose build` with
		# no `up`).
		cur_id=$(running_image "$svc")
		[ -n "$cur_id" ] || cur_id=$(image_id "$REPO:$TAG_OF_REF")
		base=$(baseline "$svc")
		refs+=("$REPO $TAG_OF_REF")
		news+=("$new_id")
		curs+=("$cur_id")
		checks+=("$svc|$new_id|${base% *}|${base#* }")
	done
	local i=0
	for svc in "$@"; do
		read -r REPO TAG_OF_REF <<<"${refs[$i]}"
		new_id=${news[$i]}
		cur_id=${curs[$i]}
		i=$((i + 1))
		if [ "$cur_id" = "$new_id" ]; then
			log "$svc: already running $tag (${new_id:7:12})"
		elif [ -n "$cur_id" ]; then
			$DOCKER tag "$cur_id" "$REPO:$ROLLBACK_TAG"
			revert+=("$svc")
			log "$svc: kept the image it runs, ${cur_id:7:12}, as $REPO:$ROLLBACK_TAG"
		else
			log "$svc: no current image, so nothing to roll back to"
		fi
		# Point the compose tag at the release even when the container
		# already runs it: compose runs whatever the tag names.
		$DOCKER tag "$REPO:$tag" "$REPO:$TAG_OF_REF"
		if [ "$cur_id" != "$new_id" ]; then
			log "$svc: $REPO:$TAG_OF_REF -> $tag (${new_id:7:12})"
		fi
	done
	if ! dc up -d --no-deps --no-build "$@" || ! verify "${checks[@]}"; then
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
	local svc ref id base
	local -a refs=() ids=() checks=()
	# Check every service first so a missing image can't leave the
	# stack half rolled back.
	for svc in "$@"; do
		ref=$(image_ref "$svc")
		[ -n "$ref" ] || die "service '$svc' has no image in ${COMPOSE_FILES[*]}"
		split_ref "$ref"
		id=$(image_id "$REPO:$ROLLBACK_TAG")
		[ -n "$id" ] || die "$svc: no $REPO:$ROLLBACK_TAG image to roll back to"
		base=$(baseline "$svc")
		refs+=("$REPO $TAG_OF_REF")
		ids+=("$id")
		checks+=("$svc|$id|${base% *}|${base#* }")
	done
	local i=0
	for svc in "$@"; do
		read -r REPO TAG_OF_REF <<<"${refs[$i]}"
		id=${ids[$i]}
		$DOCKER tag "$REPO:$ROLLBACK_TAG" "$REPO:$TAG_OF_REF"
		log "$svc: $REPO:$TAG_OF_REF -> $ROLLBACK_TAG (${id:7:12})"
		i=$((i + 1))
	done
	dc up -d --no-deps --no-build "$@" && verify "${checks[@]}"
}

cmd=${1:-}
[ -n "$cmd" ] || die "usage: $0 build|deploy|rollback ... (see the header of this script)"
shift
case $cmd in
build) build "$@" ;;
deploy | rollback)
	# Name the files in the transcript, so a missing override shows.
	log "compose files: ${COMPOSE_FILES[*]}"
	"$cmd" "$@"
	;;
*) die "unknown command '$cmd' (build|deploy|rollback)" ;;
esac
