#!/bin/sh
# This harness's declaration is the one installed: a switch to another
# harness overwrote it, and nothing removes what an earlier harness installed.
exec cmp -s harness-restart.json /usr/local/libexec/discobox/harness-restart.json
