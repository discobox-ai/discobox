# The bundle: the harness's own feature (provision.yaml) under
# /features/<name>/, and its manifest in labels, built FROM scratch because it
# is applied by the sandbox agent, never run (ADR 26-10-16-423 §2). A third
# party extends a harness by building FROM this one and adding a feature of
# its own beside it.
FROM scratch AS bundle
ARG HARNESS_METADATA
# Required, and refused by the build itself rather than trusted: an omitted
# argument labels this bundle with the empty string, which parses as a build
# that forgot rather than as a bundle declaring nothing, and only a running
# server would ever say so. A FROM scratch stage has no shell to check it in,
# so the expansion does.
LABEL io.discobox.image.v1="${HARNESS_METADATA:?HARNESS_METADATA build argument is required: pass --build-arg HARNESS_METADATA=\"\$(jq -c . harness/codex-cli/image.json)\"}"
COPY harness/codex-cli/agent.conf harness/codex-cli/check-cli.sh harness/codex-cli/check-launcher.sh harness/codex-cli/hooks.json harness/codex-cli/install-cli.sh harness/codex-cli/launch.sh harness/codex-cli/trust.cjs harness/codex-cli/provision.yaml harness/codex-cli/system-config.toml harness/codex-cli/check-restart.sh harness/codex-cli/harness-restart.json /features/codex-cli/
COPY harness/codex-cli/capture.sh harness/codex-cli/image.json /features/codex-cli/
COPY harness/codex-cli/codex-normalize.cjs /features/codex-cli/
# The exporter is owned by this harness; the generic platform has no JS runtime.
COPY harness/capture/runtime.cjs harness/capture/signin.cjs harness/capture/settings.cjs harness/capture/settings-LICENSE.txt /features/codex-cli/harness-capture/
COPY harness/codex-cli/codex-signin.cjs /features/codex-cli/
# The sign-in engine every launcher that writes a sign-in shares.
