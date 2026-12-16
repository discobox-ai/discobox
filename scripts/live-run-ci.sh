#!/usr/bin/env bash
# CI's live run of one remote driver (go tool task ci:live-run DRIVER=...),
# which the daily Live providers workflow runs (ADR 26-12-08-246).
#
# Usage: scripts/live-run-ci.sh DRIVER [sweep]
#
# It skips, and exits 0, when the driver's key variable (BOXD_API_KEY or
# ARCHIL_API_KEY) is empty, or when this commit's server
# does not link the driver. Otherwise it builds this commit's server, CLI,
# disco-vm and bundles, starts an isolated server on a Unix socket, as the
# Docker UX smoke does (test/ux-smoke/run.py), and runs scripts/live-run.sh
# against it. With ANTHROPIC_API_KEY set, that key becomes a project secret
# bound to Claude Code and routed to api.anthropic.com alone; without it the
# run passes --harness-check no.
#
# Everything is kept under build/live-run/DRIVER: the evidence (the report
# among it), the server's log and the build logs. summary.md there is what
# the workflow puts in the run's summary: the report, or why it skipped.
# The workflow uploads only summary.md and the evidence, since artifacts are
# public; the sweep prints the server log's tail to the job log instead,
# where GitHub masks the secrets. The exit status is live-run.sh's.
#
# With sweep, it prints the server log's tail, removes what is left in the
# scopes a run recorded (evidence/scopes), appends what it removed or could
# not to summary.md, and exits non-zero if anything could not be listed or
# removed. The workflow runs it after a job that failed or was cancelled:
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

# sweep removes what disco-vm still holds in the recorded scopes: machines
# (committed ones too), caches, and keys issued for the run's pools (named
# for the pool's scope, as live-run.sh's leftovers reads them).
# Each step it takes, or could not, is a line of the job log and of the
# summary's Sweep section, which the issue for a red run is filed from.
sweep() {
	local file=$out/evidence/scopes region kind scope out_ names caches keys prefixes='' rc=0 n
	# A run cut short never returns to print the server log, and the log is
	# not uploaded, so the job log is where it is kept.
	if [ -s "$out/server.log" ]; then
		echo "--- server.log, last 200 lines"
		tail -n 200 "$out/server.log" || true
		echo "--- sweep"
	fi
	mkdir -p "$out"
	printf '\n## Sweep\n\n' >>"$summary"
	if [ ! -s "$file" ]; then
		said "no scopes recorded, so the run made nothing on $driver"
		return 0
	fi
	[ -n "${!key_var:-}" ] || { failed "\$$key_var is not set, so nothing was swept"; return 1; }
	[ -x ./build/disco-vm ] || { failed "./build/disco-vm was not built, so nothing was swept"; return 1; }
	region=$(awk '$1 == "region" { print $2 }' "$file")
	while read -r kind scope; do [ "$kind" = pool ] && prefixes="$prefixes $scope-"; done <"$file"
	while read -r kind scope; do
		[ "$kind" = provider ] || [ "$kind" = pool ] || continue
		dvm() { BOXD_REGION=$region ARCHIL_REGION=$region ./build/disco-vm --driver "$driver" --pool "$scope" "$@"; }
		if out_=$(dvm ls -a 2>&1); then
			names=$(printf '%s\n' "$out_" | awk 'NR > 1 && $2 != "" { print $2 }')
			for n in $names; do
				if dvm rm --force "$n"; then said "removed machine $n in $scope"; else failed "could not remove machine $n in $scope"; rc=1; fi
			done
		else
			failed "could not list $scope's machines: $out_"; rc=1
		fi
		# An answer jq cannot read is reported, and the other scopes are still
		# swept (set -e would end the sweep at a failed assignment).
		if out_=$(dvm cache ls --json 2>&1) && caches=$(printf '%s' "$out_" | jq -r '.[]?.key // empty' 2>/dev/null); then
			for n in $caches; do
				if dvm cache rm "$n"; then said "removed cache $n in $scope"; else failed "could not remove cache $n in $scope"; rc=1; fi
			done
		else
			failed "could not list $scope's caches: $out_"; rc=1
		fi
		# Keys issued for the run's pools. A driver that issues none, or boxd
		# to an API key, refuses the listing; those refusals are the ones
		# live-run.sh's leftovers tolerates, and any other failure fails.
		if [ -z "$prefixes" ]; then
			:
		elif out_=$(dvm key ls --json 2>&1); then
			if keys=$(jq -r --arg p "$prefixes" '($p | split(" ") | map(select(. != ""))) as $ps | .[]? | select(.name as $n | any($ps[]; . as $q | $n | startswith($q))) | .id' <<<"$out_" 2>&1); then
				for n in $keys; do
					if dvm key revoke "$n"; then said "revoked key $n in $scope"; else failed "could not revoke key $n in $scope"; rc=1; fi
				done
			else
				failed "could not read $scope's keys: $keys: $out_"; rc=1
			fi
		elif grep -qiE 'PermissionDenied|permission denied|interactive session|not supported' <<<"$out_"; then
			said "$driver lists no keys in $scope: $out_"
		else
			failed "could not list $scope's keys: $out_"; rc=1
		fi
	done <"$file"
	[ "$rc" != 0 ] || said "every listing answered, and everything found was removed"
	return "$rc"
}
said() { echo "sweep: $*"; printf -- '- %s\n' "$*" >>"$summary"; }
failed() { echo "sweep: $*" >&2; printf -- '- **Failed:** %s\n' "$*" >>"$summary"; }
if [ "${2:-}" = sweep ]; then
	sweep
	exit
fi

rm -rf "$out"
mkdir -p "$out"
# What a job that fails before the live run starts (go list, the builds, the
# server) leaves as its summary, for the issue filed from it.
printf '# Live run: %s\n\nFailed before the live run started; see the job log.\n' "$driver" >"$summary"

skip() {
	echo "SKIP live run on $driver: $1"
	printf '# Live run: %s\n\nSkipped: %s\n' "$driver" "$1" >"$summary"
	exit 0
}
[ -n "${!key_var:-}" ] || skip "\$$key_var is not set, so there is no key for this driver"
# A go list that fails is the job's failure, not a skip.
deps=$(go list -deps ./server/cmd/discobox-server) || { echo "go list of discobox-server failed" >&2; exit 1; }
if ! grep -qx "github.com/discobox-ai/vm/pkg/machine/$driver" <<<"$deps"; then
	skip "this commit's discobox-server does not link the $driver driver"
fi

run=$(od -An -N6 -tx1 /dev/urandom | tr -d ' \n')
builder=live-run-$run
builder_made=0
base=discobox-live-base:$run
server_pid=
# shellcheck disable=SC2317,SC2329 # Invoked by the EXIT trap.
cleanup() {
	set +e
	if [ -n "$server_pid" ] && kill -0 "$server_pid" 2>/dev/null; then
		kill -TERM "$server_pid"
		for _ in $(seq 15); do kill -0 "$server_pid" 2>/dev/null || break; sleep 1; done
		kill -KILL "$server_pid" 2>/dev/null
	fi
	[ "$builder_made" = 0 ] || docker buildx rm "$builder" >/dev/null 2>&1
	docker image rm "$base" >/dev/null 2>&1
	# Build inputs and the server's state (its database holds the sealed
	# secrets), not evidence.
	rm -rf "${out:?}"/*.tar "${out:?}"/bin "${out:?}"/data "${out:?}"/config "${out:?}"/cache "${out:?}"/state "${out:?}"/xdg-* "${out:?}"/db.sqlite*
}
trap cleanup EXIT
trap 'exit 130' INT TERM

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

echo "--- server"
# The run's own server: nothing of the caller's server configuration, no
# host provider or default pool, and none of the keys in its environment.
# The provider key reaches it in the provider's config, and the harness key
# as a project secret.
sock=$out/server.sock
: >"$out/empty.env"
while IFS= read -r var; do unset "$var"; done < <(compgen -e | grep -E '^(DISCOBOX_|DATABASE_|DISPATCHER_)' || true)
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
	exec "$out/bin/discobox-server"
) >"$out/server.log" 2>&1 &
server_pid=$!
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
