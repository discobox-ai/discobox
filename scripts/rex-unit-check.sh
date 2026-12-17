#!/bin/sh
# Starts discobox-rex-user.service as a box's rex feature installs it, with the
# installed rex, and checks it comes up: rex is not pinned, so this is where a
# release that no longer takes the unit's flags, or never reports itself
# ready, shows. It runs as root here, for the tests that follow it. Run as
# root, on a machine that is thrown away.
set -eu

unit=discobox-rex-user.service
socket=/run/discobox/rex/server.sock

install -m 0644 "$(dirname "$0")/../sandbox-agent/features/rex/systemd/$unit" "/etc/systemd/system/$unit"
# What the agent writes before it starts the unit.
mkdir -p "/run/systemd/system/$unit.d" /run/discobox/rex-config
printf '[Service]\nUser=root\nEnvironment=DISCOBOX_REX_RESTORE=true\n' >"/run/systemd/system/$unit.d/10-discobox.conf"
: >/run/discobox/rex-config/init.lua
systemctl daemon-reload
# Type=notify: this returns once rex says it is ready, or fails.
if ! systemctl start "$unit"; then
	journalctl --no-pager -u "$unit" >&2
	exit 1
fi
got=$(stat -c '%a %U' "$socket")
systemctl stop "$unit"
# The exec tests that follow run under it with restore off, as a root run user
# has it.
printf '[Service]\nUser=root\nEnvironment=DISCOBOX_REX_RESTORE=false\n' >"/run/systemd/system/$unit.d/10-discobox.conf"
systemctl daemon-reload
if [ "$got" != "600 root" ]; then
	echo "$socket is $got, want 600 root" >&2
	exit 1
fi
