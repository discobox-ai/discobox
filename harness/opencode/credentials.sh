#!/bin/sh
# opencode-credentials: puts the credentials the harness configuration delivers
# into opencode's own store (ADR 26-10-15-848 §3, §4).
#
# opencode 2 keeps credentials as rows in its SQLite database, which a harness
# config cannot deliver as a file. What it delivers instead is
# opencode's own interchange format — `opencode auth export` output, with each
# provider's sentinel in place of its secret — as a resolved credential document,
# and this script imports it through `opencode auth import`, opencode's
# supported write path.
#
#   opencode-credentials restore
#       Make the store hold the delivered credentials, the sign-ins included.
#       The harness's credential restore command, which the sandbox agent runs
#       every pass (ADR 26-12-23-117 §2). It leaves a store opencode has not
#       created yet for a launch.
#   opencode-credentials sync
#       The same, before a launch. It runs no opencode command when what is
#       delivered is what was last synced, since each can take 10 to 40
#       seconds in a busy sandbox and the pass catches what differs.
#
# The credentials the image delivers carry fixed ids, cred_discobox_<provider>.
# A provider that is delivered one holds no other: an account connected inside
# the sandbox for it is logged out. A provider delivered nothing is left alone.
# This script is the one place that id is made.
#
# What `opencode auth export` prints can hold real tokens. It is kept in
# variables and pipes: never on a command line, in an environment or in a file.
set -eu

# An assignment to a variable the caller exported stays exported, so these,
# which hold what a store holds, are unset first.
unset out want have changes missing signins list

# Home-relative, as harness files are.
CREDENTIALS_PATH=.config/discobox/opencode-credentials.json
LEGACY_AUTH_PATH=.local/share/opencode/auth.json
SIGNINS_PATH=.config/discobox/opencode-signins.json
CONTEXT_PATH=.config/discobox/harness-sentinels.json
LIBEXEC=/usr/local/libexec/discobox

# own stamps each entry as the image's: a fixed id per provider, active, so a
# credential it delivers takes over from whatever its provider used before.
own() {
	jq '[.[] | {
		id: ("cred_discobox_" + (.integrationID | gsub("[^A-Za-z0-9_-]"; "_"))),
		integrationID,
		label: "Discobox",
		active: true,
		value
	}]'
}

# from_auth_json is opencode's own legacy import, entry for entry (measured on
# 2.0.29): opencode 2 runs the same mapping when it first opens a database
# opencode 1 made beside an auth.json, and not for a database it creates
# fresh. An OAuth sign-in's method is ChatGPT's browser login for openai, a
# device code for github-copilot, opencode and xai, and opencode's generic
# "oauth" for any other. A wellknown entry's token becomes a key; the URL
# opencode fetched configuration from is not carried.
from_auth_json() {
	jq '
		[to_entries[]
		| select(.value | type == "object")
		| (.key | sub("/+$"; "")) as $id
		| select($id != "")
		| .value as $v
		| (if $v.type == "api" then
				{type: "key", key: $v.key} + (if $v.metadata then {metadata: $v.metadata} else {} end)
			elif $v.type == "wellknown" then
				{type: "key", key: $v.token}
			elif $v.type == "oauth" then
				{
					type: "oauth",
					methodID: (if $id == "openai" then "chatgpt-browser"
						elif ($id | IN("github-copilot", "opencode", "xai")) then "device"
						else "oauth" end),
					refresh: $v.refresh,
					access: $v.access,
					expires: $v.expires
				} + (if $v.accountId or $v.enterpriseUrl then
					{metadata: ((if $v.accountId then {accountID: $v.accountId} else {} end)
						+ (if $v.enterpriseUrl then {enterpriseUrl: $v.enterpriseUrl} else {} end))}
				else {} end)
			else empty end) as $value
		| {integrationID: $id, value: $value}]
	' | own
}

# configured prints the import entries the configuration delivered into this home.
configured() {
	if [ -f "$HOME/$CREDENTIALS_PATH" ]; then
		jq -c 'if type == "array" then . else [] end' "$HOME/$CREDENTIALS_PATH"
	elif [ -f "$HOME/$LEGACY_AUTH_PATH" ]; then
		from_auth_json <"$HOME/$LEGACY_AUTH_PATH" | jq -c .
	else
		echo '[]'
	fi
}

# current prints the sentinels the box is delivered now.
current() {
	if [ -f "$HOME/$CONTEXT_PATH" ]; then
		jq -c '[(.sentinels // {})[]]' "$HOME/$CONTEXT_PATH"
	else
		echo '[]'
	fi
}

# delivered prints the import entries to hold: the configured ones, with a
# client sign-in's entry in place of its provider's (ADR 26-12-15-359 §3). The
# launcher's sign-in writer (opencode-signin.cjs) keeps the sign-ins, by
# provider, in their own file. An entry whose sentinel the box no longer has
# delivers nothing.
delivered() {
	signins='{}'
	if [ -f "$HOME/$SIGNINS_PATH" ]; then
		signins=$(jq -c 'if type == "object" then . else {} end' "$HOME/$SIGNINS_PATH")
	fi
	{
		printf '%s\n' "$signins"
		printf '%s\n' "$signins" | jq -c '[.[]]' | own
		configured
		current
	} | jq -sc '
		.[0] as $signins | .[1] as $own | .[3] as $current
		| [.[2][] | select(.integrationID as $i | $signins | has($i) | not)] + $own
		| [.[] | select([.value | .. | strings] | any(IN($current[])))]
	'
}

# export_store prints what opencode's store holds, a list, and fails on
# anything else: no output would read as a store with nothing in it to remove.
export_store() {
	out=$(opencode auth export --standalone </dev/null 2>/dev/null) || return 1
	printf '%s' "$out" | jq -e 'type == "array"' >/dev/null 2>&1 || return 1
	printf '%s' "$out"
}

# plan reads the wanted entries and the store's on standard input, and prints
# what differs: the image's credentials to log out, being of a provider no
# longer delivered or holding another value; the entries to import; the
# delivered credentials to make active; and the other accounts of delivered
# providers.
plan() {
	jq -s '
		.[0] as $want | .[1] as $have
		| [$have[] | select(.id | startswith("cred_discobox_")) | . as $h
			| select(any($want[]; .id == $h.id and .value == $h.value) | not)] as $stale
		| [$have[] | select(.id as $id | any($stale[]; .id == $id) | not)] as $kept
		| {
			stale: [$stale[] | [.integrationID, .id]],
			missing: [$want[] | . as $w | select(any($kept[]; .id == $w.id) | not)],
			switch: [$want[] | . as $w
				| select(any($kept[]; .id == $w.id and (.active | not)))
				| [.integrationID, .id]],
			others: [$kept[] | . as $h
				| select(any($want[]; .integrationID == $h.integrationID and .id != $h.id))
				| select(any($want[]; .id == $h.id) | not)
				| [.integrationID, .id]]
		}
	'
}

# differs reports whether the store holding $have is not as $want.
differs() {
	printf '%s\n%s\n' "$want" "$have" | plan | jq -e '[.[] | length] | add > 0' >/dev/null
}

# pairs prints one provider and credential id per line of the plan's $1.
pairs() {
	printf '%s' "$changes" | jq -r --arg k "$1" '.[$k][] | @tsv'
}

# each runs `opencode auth $1` for every pair of the plan's $2, counting a
# failure rather than stopping at it. It reads a here-document, not a pipe, so
# it runs in this shell and can count.
each() {
	list=$(pairs "$2")
	[ -n "$list" ] || return 0
	tab=$(printf '\t')
	while IFS="$tab" read -r integration id; do
		opencode auth "$1" --standalone "$integration" "$id" </dev/null >/dev/null 2>&1 || failed=1
	done <<-EOF
		$list
	EOF
}

# apply makes the store hold what is delivered, under the lock. A credential
# that differs is logged out and imported again, since import skips an id it
# already has. Import makes a credential active only for a provider that has
# no active one, and logging out a provider's active credential promotes
# another, so the store is read again before switching, and a provider's other
# accounts are logged out only once the delivered one is active.
apply() {
	want=$(delivered)
	fresh=
	if [ -f "$database" ]; then
		have=$(export_store)
	elif [ "$mode" = sync ]; then
		fresh=1
		have='[]'
	else
		return 0
	fi
	failed=0
	# The record goes before the first write, so a pass stopped partway does
	# not leave a launch believing the store is synced.
	rm -f "$synced"
	changes=$(printf '%s\n%s\n' "$want" "$have" | plan)
	each logout stale
	missing=$(printf '%s' "$changes" | jq -c '.missing')
	if [ "$missing" != "[]" ]; then
		printf '%s\n' "$missing" | opencode auth import --standalone >/dev/null 2>&1 || failed=1
	fi
	# A store this import made holds no account but the imported ones.
	if [ -z "$fresh" ] && differs; then
		have=$(export_store)
		changes=$(printf '%s\n%s\n' "$want" "$have" | plan)
		each switch switch
		if [ "$failed" -eq 0 ]; then
			each logout others
		fi
	fi
	if [ "$failed" -ne 0 ]; then
		return 1
	fi
	record "$synced" "$want"
}

# record writes content to path whole, so a reader never sees half of it.
record() {
	mkdir -p "$(dirname "$1")"
	printf '%s' "$2" >"$1.tmp" && mv "$1.tmp" "$1"
}

# run reads without the lock, and takes it, which the agent and every
# launcher's credential writer share, only when something differs.
run() {
	node "$LIBEXEC/harness-capture/signin.cjs" opencode \
		"$LIBEXEC/opencode-image.json" "$LIBEXEC/opencode-signin.cjs" restore || :
	want=$(delivered)
	if [ -f "$database" ]; then
		if [ "$mode" = sync ] && [ -f "$synced" ] && [ "$(cat "$synced")" = "$want" ]; then
			return 0
		fi
		have=$(export_store)
		if ! differs; then
			[ "$mode" = restore ] || record "$synced" "$want"
			return 0
		fi
	elif [ "$mode" = restore ] || [ "$want" = "[]" ]; then
		return 0
	fi
	mkdir -p "$HOME/.config/discobox"
	(
		flock -x 9
		apply
	) 9>"$HOME/.config/discobox/harness-capture.lock"
}

database="${XDG_DATA_HOME:-$HOME/.local/share}/opencode/opencode.db"
synced="${XDG_STATE_HOME:-$HOME/.local/state}/discobox/opencode-credentials.synced"

case ${1-} in
restore | sync)
	mode=$1
	run
	;;
*)
	printf '%s\n' "usage: opencode-credentials restore|sync" >&2
	exit 2
	;;
esac
