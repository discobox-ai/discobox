#!/bin/bash
# Node from NodeSource's apt repository, which tracks Node's own releases.
#
# The repository is configured here as NodeSource's setup script would (its
# source, keyring and pin), not by running that script: the script refreshes
# every apt source the box has, and on the Ubuntu base that is main and
# universe for three pockets, about 25 MB of indexes the box drops at build,
# none of which Node needs. That refresh was most of a cold box's wait for its
# harness (#1887). Only NodeSource's source is refreshed; the rest of the box's
# apt state is left as it is. A box missing one of nodejs's dependencies,
# which only its distribution's indexes have, refreshes everything and tries
# again.
#
# The signing key is this feature's own copy (nodesource-repo.gpg.key),
# not one fetched beside the packages it signs: NodeSource's
# 6F71F525282841EEDAF851B42F59B5F99B1BE0B4.
#
# DISCOBOX_APT_DIR and DISCOBOX_APT_GET move /etc/apt and core's apt-get for
# the tests.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive

line=25.x
apt_dir=${DISCOBOX_APT_DIR:-/etc/apt}
# Through core's apt-get, which reports apt's progress on the step's.
apt_get=${DISCOBOX_APT_GET:-/usr/local/libexec/discobox/apt-get}

arch=$(dpkg --print-architecture)
case "$arch" in
  amd64 | arm64) ;;
  *) echo "NodeSource publishes no Node for $arch" >&2; exit 1 ;;
esac

install -m 0755 -d "$apt_dir/keyrings" "$apt_dir/sources.list.d" "$apt_dir/preferences.d"
install -m 0644 nodesource-repo.gpg.key "$apt_dir/keyrings/nodesource.asc"
# What an earlier install left, the setup script's: a second entry for the
# same repository with another key is an error to apt.
rm -f "$apt_dir/sources.list.d/nodesource.list"
source=$apt_dir/sources.list.d/nodesource.sources
cat > "$source" <<EOF
Types: deb
URIs: https://deb.nodesource.com/node_$line
Suites: nodistro
Components: main
Architectures: $arch
Signed-By: $apt_dir/keyrings/nodesource.asc
EOF
# NodeSource's nodejs over the distribution's, whichever is newer.
printf '%s\n' 'Package: nodejs' 'Pin: origin deb.nodesource.com' 'Pin-Priority: 600' \
  > "$apt_dir/preferences.d/nodejs"

"$apt_get" update -o "Dir::Etc::SourceList=$source" -o Dir::Etc::SourceParts=- \
  -o APT::Get::List-Cleanup=0
if ! "$apt_get" install -y --no-install-recommends nodejs; then
  echo "discobox: installing nodejs needs the distribution's indexes; reading every source" >&2
  "$apt_get" update
  "$apt_get" install -y --no-install-recommends nodejs
fi
