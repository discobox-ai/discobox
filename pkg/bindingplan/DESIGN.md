# Credential approval plans

The server applies a plan and the CLI and console preview it. Keep the
[planner](plan.go) independent of persistence, credential minting and UI
wording so the same decision reaches the approver and the database.

`Answer` first determines which bindings will remain after approving
use of the credential. It then plans delegation against those bindings.
Planning both from the original snapshot can show a split that will
never occur. Adding routes leaves standing bindings intact.
Replacement removes additions and can preserve a delegation separately.

Distinguish replacing a grant from rebinding its variable to another
secret. A sandbox can lose its own previous use while a project or harness
grant is only shadowed. The preview needs the secret ID to tell these apart.
