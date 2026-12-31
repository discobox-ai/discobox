# Shell

The [bundle](image.json) uses the platform's login shell. It needs no
agent installation, hook publisher or login provider. Keep it in the
ordinary registry so explicit shell selection follows the same placement
and provisioning path as other harnesses.

The [reserved slug](../shellslug.go) lets the launcher distinguish this
choice from a coding harness. Leave the login shell at its prompt.
Typing a harness command here would start another shell.
