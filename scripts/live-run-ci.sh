#!/usr/bin/env bash
# CI's live run of one remote driver (go tool task ci:live-run DRIVER=...),
# which the daily Live providers workflow runs as ci:live-run:build and then
# ci:live-run:run (ADR 26-12-08-246).
#
# Usage: scripts/live-run-ci.sh DRIVER [build|run|sweep]
#
# It skips, and exits 0, when the driver's key variable (BOXD_API_KEY or
# ARCHIL_API_KEY) is empty, or when this commit's server
# does not link the driver. Otherwise it builds this commit's server, CLI,
# disco-vm and bundles, starts an isolated server on a Unix socket, as the
# Docker UX smoke does (test/ux-smoke/run.py), and runs scripts/live-run.sh
# against it. build does the building and needs no key; run does the rest
# with what build left; with neither, both, after the key is checked. The
# workflow runs them as separate steps, so that no key is in the environment
# of the step that builds, which the task action may run twice. With
# ANTHROPIC_API_KEY set, that key becomes a project secret
# bound to Claude Code and routed to api.anthropic.com alone; without it the
# run passes --harness-check no.
#
# Everything is kept under build/live-run/DRIVER: the evidence (the report
# among it), the server's log and the build logs. summary.md there is what
# the workflow puts in the run's summary: the report, or why it skipped.
# The workflow uploads only summary.md and the evidence files it names, since
# artifacts are public; the sweep prints the server log's tail to the job log
# instead, where GitHub masks the secrets. The exit status is live-run.sh's.
#
# With sweep, it stops what of the run is still running (this script,
# live-run.sh and the server), prints the server log's tail, has
# live-run.sh --sweep remove what is left in the scopes the run recorded, appends what that prints to summary.md, and exits non-zero
# if anything could not be listed or removed. The workflow runs it after a job
# that failed or was cancelled:
# a run killed past its limit, or cancelled by hand, gets seconds before its
# processes are killed, too few for live-run.sh's own cleanup.
set -euo pipefail

driver=${1:-}
case $driver in
boxd) key_var=BOXD_API_KEY ;;
archil) key_var=ARCHIL_API_KEY ;;
*) echo "usage: $0 boxd|archil" >&2; exit 2 ;;
esac
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
out=$root/build/live-run/$driver
summary=$out/summary.md

# sweep removes what a run cut short left: it stops that run's scripts and
# server, if the step's end left them running, so nothing more is made and
# nothing writes over the summary, then has live-run.sh
# remove what is in the scopes the run recorded (--sweep). What that prints is
# the summary's Sweep section, which the issue for a red run is filed from.
sweep() {
	local pid
	# The scripts first, and killed outright: asked to end, live-run.sh
	# would start its own cleanup under the sweep's.
	if pid=$(running run.pid "*scripts/live-run-ci.sh $driver *"); then
		echo "sweep: killing the run's script, still running"
		kill -KILL "$pid" 2>/dev/null || true
	fi
	if pid=$(running live.pid "*scripts/live-run.sh --driver $driver *"); then
		echo "sweep: killing the live run, still running"
		kill -KILL "$pid" 2>/dev/null || true
	fi
	if pid=$(running server.pid "$out/bin/discobox-server *"); then
		echo "sweep: stopping the run's server, still running"
		stop "$pid"
	fi
	# A run cut short never returns to print the server log, and the log is
	# not uploaded, so the job log is where it is kept.
	if [ -s "$out/server.log" ]; then
		echo "--- server.log, last 200 lines"
		tail -n 200 "$out/server.log" || true
		echo "--- sweep"
	fi
	mkdir -p "$out"
	printf '\n## Sweep\n\n' >>"$summary"
	DISCO_VM=./build/disco-vm scripts/live-run.sh --driver "$driver" --sweep \
		--evidence "$out/evidence" | tee -a "$summary"
}
# running FILE PATTERN prints the process ID recorded in $out/FILE, if that
# process is still the one recorded: its command line matches PATTERN, so a
# reused process ID is left alone.
running() {
	local pid cmd
	pid=$(cat "$out/$1" 2>/dev/null) || return 1
	cmd=$(tr '\0' ' ' <"/proc/$pid/cmdline" 2>/dev/null) || return 1
	# shellcheck disable=SC2053 # The pattern is matched as one.
	[[ $cmd == $2 ]] || return 1
	printf '%s\n' "$pid"
}
# stop ends process $1, killing it if it takes more than 15s.
stop() {
	kill -TERM "$1" 2>/dev/null || return 0
	for _ in $(seq 15); do kill -0 "$1" 2>/dev/null || return 0; sleep 1; done
	kill -KILL "$1" 2>/dev/null || true
}
skip() {
	echo "SKIP live run on $driver: $1"
	printf '# Live run: %s\n\nSkipped: %s\n' "$driver" "$1" >"$summary"
	exit 0
}
no_key="\$$key_var is not set, so there is no key for this driver"

builder_made=0
base=
server_pid=
# Set when build alone is asked for and succeeds: run needs what it made.
keep_build=0
# shellcheck disable=SC2317,SC2329 # Invoked by the EXIT trap.
cleanup() {
	set +e
	[ -z "$server_pid" ] || stop "$server_pid"
	[ "$builder_made" = 0 ] || docker buildx rm "$builder" >/dev/null 2>&1
	[ "$keep_build" = 0 ] || return
	[ -z "$base" ] || docker image rm "$base" >/dev/null 2>&1
	# Build inputs and the server's state (its database holds the sealed
	# secrets), not evidence.
	rm -rf "${out:?}"/*.tar "${out:?}"/bin "${out:?}"/data "${out:?}"/config "${out:?}"/cache "${out:?}"/state "${out:?}"/xdg-* "${out:?}"/db.sqlite*
}

# build makes what the live run needs, and records the run's name for it.
build() {
	rm -rf "$out"
	mkdir -p "$out"
	# What a job that fails before the live run starts (go list, the builds,
	# the server) leaves as its summary, for the issue filed from it.
	printf '# Live run: %s\n\nFailed before the live run started; see the job log.\n' "$driver" >"$summary"
	# A go list that fails is the job's failure, not a skip.
	deps=$(go list -deps ./server/cmd/discobox-server) || { echo "go list of discobox-server failed" >&2; exit 1; }
	if ! grep -qx "github.com/discobox-ai/vm/pkg/machine/$driver" <<<"$deps"; then
		touch "$out/unlinked"
		skip "this commit's discobox-server does not link the $driver driver"
	fi

	run=$(od -An -N6 -tx1 /dev/urandom | tr -d ' \n')
	builder=live-run-$run
	base=discobox-live-base:$run
	echo "$run" >"$out/run-id"

	echo "--- build"
	started=$SECONDS
	go tool task live-run:build
	mkdir -p "$out/bin"
	go build -o "$out/bin/" ./server/cmd/discobox-server
	# The builder a local build uses (buildx:local-builder), as the UX smoke
	# chooses it: the daemon's own on containerd's image store, else one of this
	# run's own.
	chosen=$(go tool task --silent buildx:local-builder BUILDX_BUILDER="$builder")
	if [ "$chosen" = "$builder" ]; then
		docker buildx create --name "$builder" --driver docker-container >/dev/null
		builder_made=1
	fi
	docker buildx inspect --bootstrap "$chosen" >/dev/null
	# bundle NAME DOCKERFILE CONTEXT [BUILD FLAGS...] exports a bundle as an OCI
	# layout and writes its manifest entry to NAME.json.
	bundle() {
		local name=$1 file=$2 context=$3 digest
		shift 3
		docker buildx build --builder "$chosen" --provenance=false -f "$file" \
			--output "type=oci,dest=$out/$name.tar" "$@" "$context" >"$out/build-$name.log" 2>&1
		digest=$(tar -xOf "$out/$name.tar" index.json | jq -r '.manifests[0].digest')
		jq -n --arg ref "discobox-live-$name:$run" --arg digest "$digest" --arg layout "$out/$name.tar" \
			'{reference: $ref, digest: $digest, layout: $layout}' >"$out/$name.json"
	}
	pids=()
	# The dev manifest needs an image, and the sandbox base image is the one the
	# UX smoke names. No Docker pool is made, so nothing runs it.
	go tool task build:sandbox-base-image BASE_IMAGE="$base" >"$out/build-base.log" 2>&1 & pids+=($!)
	bundle pool pool-agent/Dockerfile . & pids+=($!)
	bundle agent sandbox-agent/Dockerfile . --target agent & pids+=($!)
	bundle platform sandbox-agent/Dockerfile . --target platform \
		--build-arg "IMAGE_LAYER_METADATA=$(jq -c . sandbox-agent/image.json)" & pids+=($!)
	bundle claude-code harness/claude-code/Dockerfile . \
		--build-arg "HARNESS_METADATA=$(jq -c . harness/claude-code/image.json)" & pids+=($!)
	failed=0
	for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
	if [ "$failed" = 1 ]; then
		tail -n 40 "$out"/build-*.log >&2
		echo "a build failed; its log is in $out" >&2
		exit 1
	fi
	image_id=$(docker image inspect "$base" --format '{{.Id}}')
	jq -n --arg base "$base" --arg id "$image_id" \
		--slurpfile pool "$out/pool.json" --slurpfile agent "$out/agent.json" \
		--slurpfile platform "$out/platform.json" --slurpfile harness "$out/claude-code.json" \
		'{version: 1, images: [{reference: $base, id: $id}], bundles: ($pool + $agent + $platform + $harness)}' >"$out/manifest.json"
	echo "built in $((SECONDS - started))s"
}

# live starts the server and runs the live run against it, from what build made.
live() {
	if [ -e "$out/unlinked" ]; then
		echo "SKIP live run on $driver: the build skipped it"
		exit 0
	fi
	run=$(cat "$out/run-id" 2>/dev/null) || { echo "nothing is built; run $0 $driver build first" >&2; exit 1; }
	base=discobox-live-base:$run
	[ -n "${!key_var:-}" ] || skip "$no_key"
	echo "$$" >"$out/run.pid"
	echo "--- server"
	# The run's own server: nothing of the caller's server configuration, no
	# host provider or default pool, and none of the keys in its environment.
	# The provider key reaches it in the provider's config, and the harness key
	# as a project secret.
	sock=$out/server.sock
	: >"$out/empty.env"
	# awk lists the variables because the Bash in nix develop has no compgen.
	# The list goes through a variable because a failed command in < <(...)
	# does not stop the script.
	inherited=$(LC_ALL=C awk 'BEGIN { for (v in ENVIRON) if (v ~ /^(DISCOBOX|DATABASE|DISPATCHER)_[A-Za-z0-9_]*$/) print v }') ||
		{ echo "could not list the caller's server configuration to unset it" >&2; exit 1; }
	for var in $inherited; do unset "$var"; done
	export DISCOBOX_DATA_DIR=$out/data DISCOBOX_CONFIG_DIR=$out/config DISCOBOX_CACHE_DIR=$out/cache DISCOBOX_STATE_DIR=$out/state
	export XDG_CONFIG_HOME=$out/xdg-config XDG_DATA_HOME=$out/xdg-data XDG_CACHE_HOME=$out/xdg-cache XDG_STATE_HOME=$out/xdg-state
	export DISCOBOX_ENV_FILE=$out/empty.env DISCOBOX_CONFIG_FILE=
	(
		export DISCOBOX_SERVER_LISTEN=unix://$sock DATABASE_DSN=$out/db.sqlite
		export DISCOBOX_INSTALL_DEFAULT_PROVIDER=false
		export DISCOBOX_DEV_DOCKER_IMAGE_SYNC=true DISCOBOX_DEV_DOCKER_IMAGE_MANIFEST=$out/manifest.json
		export DISCOBOX_DOCKER_SANDBOX_BASE_IMAGE=$base
		DISCOBOX_POOL_AGENT_BUNDLE=$(jq -r .reference "$out/pool.json")
		DISCOBOX_AGENT_BUNDLE=$(jq -r .reference "$out/agent.json")
		DISCOBOX_PLATFORM_BUNDLE=$(jq -r .reference "$out/platform.json")
		DISCOBOX_HARNESS_CLAUDE_CODE_BUNDLE=$(jq -r .reference "$out/claude-code.json")
		export DISCOBOX_POOL_AGENT_BUNDLE DISCOBOX_AGENT_BUNDLE DISCOBOX_PLATFORM_BUNDLE DISCOBOX_HARNESS_CLAUDE_CODE_BUNDLE
		unset BOXD_API_KEY ARCHIL_API_KEY ANTHROPIC_API_KEY
		# A session of its own: an interrupt at a terminal goes to the whole
		# group, and the live run's cleanup still needs the server.
		exec setsid "$out/bin/discobox-server"
	) >"$out/server.log" 2>&1 &
	server_pid=$!
	echo "$server_pid" >"$out/server.pid"
	flags=(--server "unix://$sock" --project default --auto-start-server=false)
	dc() { ./build/discobox "${flags[@]}" "$@"; }
	for _ in $(seq 120); do
		kill -0 "$server_pid" 2>/dev/null || { tail -n 40 "$out/server.log" >&2; echo "the server exited; see $out/server.log" >&2; exit 1; }
		if dc -o json admin harness get claude-code >/dev/null 2>&1; then break; fi
		sleep 1
	done
	dc -o json admin harness get claude-code >/dev/null || { tail -n 40 "$out/server.log" >&2; echo "the server has no claude-code harness after 120s" >&2; exit 1; }

	harness_check=no
	if [ -n "${ANTHROPIC_API_KEY:-}" ]; then
		# From a private file, so the key is never on a command line.
		value=$(mktemp)
		chmod 600 "$value"
		jq -n '{token: $ENV.ANTHROPIC_API_KEY}' >"$value"
		dc -o json secret create --name anthropic --type token --route api.anthropic.com --value-json "@$value" >/dev/null || { rm -f "$value"; exit 1; }
		rm -f "$value"
		dc secret bind anthropic --harness claude-code --as ANTHROPIC_API_KEY --route api.anthropic.com >/dev/null
		harness_check=yes
	fi
	# The live run needs its driver's key alone.
	for var in BOXD_API_KEY ARCHIL_API_KEY ANTHROPIC_API_KEY; do
		[ "$var" = "$key_var" ] || unset "$var"
	done

	echo "--- live run"
	rc=0
	# Until live-run.sh returns and its report replaces it, this is what a run
	# cut short (past the step's limit, or cancelled) leaves as its summary.
	printf '# Live run: %s\n\nThe live run started at %s and did not finish: the step ran out of time or the job was cancelled before live-run.sh wrote its report. See the job log; the sweep below removed what it left.\n' \
		"$driver" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$summary"
	DISCOBOX=./build/discobox DISCO_VM=./build/disco-vm scripts/live-run.sh --driver "$driver" \
		--egress-narrowed no --harness-check "$harness_check" --evidence "$out/evidence" "${flags[@]}" &
	live=$!
	echo "$live" >"$out/live.pid"
	# A signal that reaches this script, as an interrupt does when it is run
	# by hand, goes to the live run, whose own cleanup removes what it made while
	# the server is still up. In CI a cancelled or timed-out step is killed
	# seconds later, too soon for that, and the workflow's sweep step cleans up
	# instead (ADR 26-12-08-246 §4).
	trap 'kill -TERM "$live" 2>/dev/null' INT TERM
	wait "$live" || rc=$?
	if kill -0 "$live" 2>/dev/null; then wait "$live" || rc=$?; fi
	trap - INT TERM
	if [ -s "$out/evidence/report.md" ]; then cp "$out/evidence/report.md" "$summary"; fi
	exit "$rc"
}

trap cleanup EXIT
trap 'exit 130' INT TERM
case ${2:-} in
sweep)
	keep_build=1
	sweep
	;;
build)
	build
	keep_build=1
	;;
run) live ;;
"")
	# Without a key there is nothing to build for.
	if [ -z "${!key_var:-}" ]; then
		rm -rf "$out"
		mkdir -p "$out"
		skip "$no_key"
	fi
	build
	live
	;;
*) echo "usage: $0 boxd|archil [build|run|sweep]" >&2; exit 2 ;;
esac
