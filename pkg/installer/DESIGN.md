# CLI installers

[Stamp](installer.go) embeds the release tag, digest and size of each
CLI binary in [install.sh](install.sh) and [install.ps1](install.ps1).
The release builder and tests use the same embedded source scripts.
Restrict interpolated values to syntax safe in both languages and require
each marker exactly once.

## Selecting a release

A stamped script defaults to its own release without a channel lookup.
An explicit version takes precedence over channel selection. If the
resolved tag differs, run the script published with that tag so its
installation logic and expected binary digests agree. The unstamped
source must hand off. A mismatched delegated script fails rather than
delegating again.

Main builds come from a separate release repository. For ordinary releases
the download can fall back from the mirror to GitHub. A partial file can
be reused during the current run. A range refusal or invalid resumed
download needs a clean retry. Verify the complete binary against the
selected script's stamp before executing it.

## Publication

On Unix the verified CLI invokes the [install manager](../../internal/cliinstall/DESIGN.md)
for publication, command links, PATH consent and uninstall state.
PowerShell on Unix hands off to the selected release's shell script.
On Windows, PowerShell handles replacement and can restore the old CLI
when policy blocks execution.

Verify the client without starting a server. Staging server assets is a
separate opt-in operation, so a stage failure can follow a successful
CLI installation.
