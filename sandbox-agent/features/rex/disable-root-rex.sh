#!/bin/sh
# The root rex an earlier release enabled is not started again (ADR
# 26-12-12-338 §7). One that is running stays until the box starts again, so
# an upgrade takes no terminal away.
set -eu

[ ! -e /etc/systemd/system/discobox-rex.service ] || systemctl disable discobox-rex.service
