#!/bin/sh
# Starts discobox-rex.service as a box's rex feature installs it, with the
# installed rex, and checks it comes up: rex is not pinned, so this is where a
# release that no longer takes the unit's flags, or never reports itself
# ready, shows. Run as root, on a machine that is thrown away.
set -eu

unit=discobox-rex.service
socket=/run/discobox/rex/server.sock

install -m 0644 "$(dirname "$0")/../sandbox-agent/features/rex/systemd/$unit" "/etc/systemd/system/$unit"
systemctl daemon-reload
# Type=notify: this returns once rex says it is ready, or fails.
if ! systemctl start "$unit"; then
	journalctl --no-pager -u "$unit" >&2
	exit 1
fi
got=$(stat -c '%a %U' "$socket")
systemctl stop "$unit"
if [ "$got" != "600 root" ]; then
	echo "$socket is $got, want 600 root" >&2
	exit 1
fi
