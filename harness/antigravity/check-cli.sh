#!/bin/sh
set -eu

exec "$(dirname "$0")/link-cli.sh" --check
