FROM scratch AS bundle
ARG HARNESS_METADATA
LABEL io.discobox.image.v1="${HARNESS_METADATA:?HARNESS_METADATA build argument is required}"
COPY harness/antigravity/agent.conf harness/antigravity/check-cli.sh harness/antigravity/link-cli.sh harness/antigravity/launch.sh harness/antigravity/provision.yaml /features/antigravity/
COPY harness/antigravity/capture.sh harness/antigravity/image.json harness/antigravity/antigravity-normalize.cjs /features/antigravity/
COPY harness/capture/runtime.cjs harness/capture/settings.cjs harness/capture/settings-LICENSE.txt /features/antigravity/harness-capture/
