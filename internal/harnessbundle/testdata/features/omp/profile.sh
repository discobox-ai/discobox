# shellcheck shell=sh # Sourced by /etc/profile, never run.
# Generated from harness/omp/harness.json by discobox-harness-bundle
# (ADR 26-11-06-596). Change the declaration, not this file.
if [ -n "${HTTPS_PROXY:-}" ] && [ -z "${PI_PROXY:-}" ]; then
	export PI_PROXY="$HTTPS_PROXY"
fi
