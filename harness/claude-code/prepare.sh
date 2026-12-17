#!/bin/sh
# Every step the launcher takes before it starts Claude Code that a resume which
# skips the launcher would lose (ADR 26-12-12-338 §4): the launcher runs this,
# and a shell rex restored runs it before rex types `claude --resume`. There is
# one copy, and it is safe to run again.
set -eu

# Claude Code's memory lives in the primary source's durable data, keyed by the
# uid the way the pool cache is (ADR 0094): every sandbox on a source mounts the
# same tree whatever uid it runs as, so sandboxes that agree on a uid share
# memories, and one that does not can neither write the other's files nor take
# them over. The mount's root is chowned to whoever created a sandbox last, so
# the partition is made through sudo rather than depending on who owns its
# parent.
#
# The path names the uid, so the image's static managed settings cannot carry
# it. The launcher writes it as a managed-settings drop-in instead: policy, like
# the rest of the image's Claude Code settings, so a `claude` typed into any
# shell afterwards finds the same memory, `.claude/settings.json` (which a
# saved harness change replaces) never holds it, and nothing that file says outranks
# it.
SOURCE_DATA=/.discobox/data-per-source/primary
MANAGED_DROP_INS=/etc/claude-code/managed-settings.d
USER_DATA="$SOURCE_DATA/users/$(id -u)"
MEMORIES="$USER_DATA/harnesses/claude-code/memories"
# Where memories lived before they were keyed by uid. They are carried over
# only to the uid that owns them, never claimed by another.
LEGACY_MEMORIES="$SOURCE_DATA/harnesses/claude-code/memories"

if [ -d "$SOURCE_DATA" ]; then
	if sudo -n install -d -m 0755 "$SOURCE_DATA/users" &&
		sudo -n install -d -o "$(id -u)" -g "$(id -g)" -m 0700 "$USER_DATA"; then
		if [ ! -e "$MEMORIES" ] && [ -d "$LEGACY_MEMORIES" ] &&
			[ "$(stat -c %u "$LEGACY_MEMORIES")" = "$(id -u)" ]; then
			mkdir -p "$(dirname "$MEMORIES")"
			cp -a "$LEGACY_MEMORIES" "$MEMORIES" ||
				printf '%s\n' "discobox: could not carry over Claude Code memories from $LEGACY_MEMORIES" >&2
		fi
		mkdir -p "$MEMORIES"
		if ! sudo -n install -d -m 0755 "$MANAGED_DROP_INS" ||
			! printf '{"autoMemoryDirectory":"%s"}\n' "$MEMORIES" |
			sudo -n tee "$MANAGED_DROP_INS/discobox-memory.json" >/dev/null; then
			printf '%s\n' "discobox: could not record source-scoped Claude Code memories; using local storage" >&2
		fi
	else
		printf '%s\n' "discobox: could not prepare source-scoped Claude Code memories; using local storage" >&2
	fi
fi

# A client sign-in (ADR 26-12-15-359 §3) is written into Claude Code's
# credential files before every launch, over any login there for its
# provider, and once it is signed out, what was written for it is taken out.
# It runs before init, which then leaves a signed-in variable alone. A failure
# is reported and the launch goes on.
mkdir -p "$HOME/.config/discobox"
flock -x "$HOME/.config/discobox/harness-capture.lock" \
	node /usr/local/libexec/discobox/harness-capture/signin.cjs claude-code \
	/usr/local/libexec/discobox/claude-code-image.json /usr/local/libexec/discobox/claude-code-signin.cjs || :

exec /usr/local/libexec/discobox/claude-code-capture init
