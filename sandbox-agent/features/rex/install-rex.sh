#!/bin/sh
# rex by its own installer (download-rex.sh), which adds its package repository
# and installs the newest release of its stable channel. Bounded, so that a
# stall fails the step rather than holding the apt lock for as long as the box
# is up. The installer stays: this step can run again when the download is
# skipped.
set -eu

timeout --kill-after=30 600 sh /usr/local/lib/discobox/rex-install.sh
