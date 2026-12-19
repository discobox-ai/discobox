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
LABEL io.discobox.image.v1="${HARNESS_METADATA:?HARNESS_METADATA build argument is required: pass --build-arg HARNESS_METADATA=\"\$(jq -c . harness/opencode/image.json)\"}"
COPY harness/opencode/agent.conf harness/opencode/check-cli.sh harness/opencode/check-launcher.sh harness/opencode/credentials.sh harness/opencode/install-cli.sh harness/opencode/launch.sh harness/opencode/managed-config.json harness/opencode/provision.yaml harness/opencode/check-restart.sh harness/opencode/harness-restart.json /features/opencode/
COPY harness/opencode/hook-plugin /features/opencode/hook-plugin
COPY harness/opencode/launch-plugin /features/opencode/launch-plugin
COPY harness/opencode/capture.sh harness/opencode/image.json harness/opencode/opencode-normalize.cjs /features/opencode/
# The exporter is owned by this harness; the generic platform has no JS runtime.
COPY harness/capture/runtime.cjs harness/capture/signin.cjs harness/capture/settings.cjs harness/capture/settings-LICENSE.txt /features/opencode/harness-capture/
COPY harness/opencode/opencode-signin.cjs /features/opencode/
# The sign-in engine every launcher that writes a sign-in shares.
