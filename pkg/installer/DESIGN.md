# installer

The scripts that install the discobox CLI — `install.sh` for sh and
`install.ps1` for PowerShell — and `Stamp`, which turns these source copies into
the ones a release uploads. The decision and the alternatives rejected are
[ADR 0110](../../docs/adr/0110-the-install-script-is-a-release-asset-and-a-channel-names-which-one-runs.md).

```mermaid
flowchart TD
    user["curl -sSfL https://discobox.ai | sh"]
    site["discobox-ai/site Worker<br/>discobox.ai: stable<br/>edge.discobox.ai: edge<br/>main.discobox.ai: main"]
    script["install.sh of release X<br/>stamped: X + SHA-256 and size per binary"]
    api["GitHub Releases API<br/>(only for --channel)"]
    other["install.sh of release Y"]
    binary["discobox-os-arch<br/>mirror, then GitHub<br/>checked against X's stamp"]

    user --> site --> script
    script -->|"no options"| binary
    script -->|"--channel"| api -->|"tag Y"| other
    script -->|"--version Y"| other
    other -->|"runs with --version Y"| binary
```

## Shape

- **A stamped installer installs exactly its own release.** Every other request
  — a pinned version, a channel — is resolved to a tag and handed to the
  installer *that* release uploaded, run with `--version <tag>`. The code
  installing a release is always the code it shipped, and every digest checked
  is one that release stamped. The unstamped source copy only ever hands over.
- **Stamping** replaces four marker lines (`release=`, `assets=`,
  `$release = ''`, `$assets = @{}`) with the release and, for each binary, its
  SHA-256 and size in bytes, both taken from one read of the file. `Stamp`
  validates every value against a pattern that cannot close a quote in either
  language, and requires each marker exactly once. `internal/cmd/discobox-installers` is its one caller, run by
  `release:installers` over the CLI binaries `release:publish` uploads.
- **Channels** are resolved by the script, never on the default path
  ([ADR 26-11-16-249](../../docs/adr/26-11-16-249-main-is-a-channel-built-into-its-own-repository-and-latest-is-no-channels-name.md)
  names them). `stable`, `beta` and `edge` come from one unauthenticated
  Releases API request: `stable` is the newest non-prerelease, `beta` the
  newest `vMAJOR.MINOR.PATCH`, and `edge` the newer (by version core, stable
  winning a tie) of the newest stable release and the newest prerelease. Only
  `v[0-9]*` tags count. `main` is the newest main build, read from where
  `github.com/discobox-ai/discobox-main/releases/latest` redirects, with no API
  call. `latest`, the old name for `beta`, still installs `beta` and says so.
- **Downloads** try `assets.discobox.ai/discobox/<tag>/` and then the GitHub
  release URL, moving on when a source is missing or its bytes miss the digest
  (ADR 0106). A main build's version (`-main.` in it) is fetched from
  `discobox-ai/discobox-main`'s release URL alone; a missing one says main
  builds are deleted after fourteen days and to install `--channel main`.
- **Platform refusals** run first, before a channel lookup or a hand-over,
  so a release's own installer refuses a machine even when it was asked for an
  older release whose installer did not know to: an Intel Mac, a musl Linux,
  an unreleased architecture, and Windows 10. The owner does not support
  Windows 10 and does not plan to (#1578), although the CLI's ConPTY use alone
  would run from build 17763 (ADR 0065); the floor is enforced by the installer
  only, and a binary taken from a release by hand is not checked. Windows 10 is
  a client edition below build 22000, the first Windows 11, read from the
  registry, which no compatibility shim rewrites; a Server edition is not
  asked. `install.sh` sends every Windows shell to `install.ps1`, so the
  Windows refusal is that script's alone. The winget manifest's
  `MinimumOSVersion` is the same build, but winget cannot tell editions apart,
  so winget also refuses Server 2019 and 2022, which the script accepts.
- **A download says it is moving.** The step line before the binary's download
  names its stamped size (`(50.2 MB)`, in MB of 1024² bytes as curl and
  PowerShell count), so a slow one never looks frozen. `install.sh` draws
  curl's `--progress-bar` when stderr is a terminal and stays silent
  otherwise. `install.ps1` downloads through `HttpWebRequest`, which draws
  nothing, so it calls `Write-Progress` itself, at most every 250 ms, and only
  on PowerShell 7 as the caller's `$ProgressPreference` has it: Windows
  PowerShell 5.1's progress display is slow enough to hold up the download it
  reports, so there the size line alone does the job. A source that fails on a
  terminal shows curl's own error, then says the next source is being tried.
- **A dropped transfer resumes.** Each source gets up to five tries. Once a
  source has sent part of the file, a failed try (a dropped or stalled
  transfer, a reconnect that fails) is retried with a `Range` from the bytes
  on disk. A source that has sent nothing yet, because it cannot be reached or
  answers with an HTTP error other than a transient 408, 429 or 5xx, ends at
  once and the next source is tried. A source that ignores or refuses the
  range, and a resumed file that misses the digest, start over from nothing on
  the same source before it is judged. install.sh runs its own loop around
  `curl -C -` rather than `--retry-all-errors` (curl 7.71+); install.ps1 uses
  `HttpWebRequest`, since `Invoke-WebRequest -Resume` is PowerShell 7's and
  `curl.exe` is neither on every Windows nor the same program elsewhere. The
  partial file lives in the run's temporary directory, so a rerun starts over:
  keeping it would be a new leftover for `discobox admin uninstall`.
- **Verification** runs `discobox version --client`, checking the installed
  binary without contacting or starting the server. When Windows refuses to
  start it under an Application Control policy, `install.ps1` removes it, puts
  back the one it replaced, and says why. It suggests turning Smart App Control
  off only when that is on and the file is unsigned. Any other policy is an
  organisation's to allow. The script never checks the signer itself: the
  stamped digest already pins the signed bytes, and Windows enforces the
  signature (ADR 26-11-24-185 §6).
- **The server is not part of the install.** Both scripts close by saying what
  the Homebrew formula's caveats say: the CLI fetches the server it was cut
  against on first use, checked against digests it carries (ADR 0099).
  `--stage` / `-Stage` does that download here instead. It is opt-in because it
  is the heaviest download we serve, and a failed stage is a failed run that
  says the CLI installed anyway.

## Unix installation

After verifying a release's digest, `install.sh` runs the downloaded CLI's
private installer entry point. The shared [CLI install manager](../../internal/cliinstall/DESIGN.md)
owns publication, retention, PATH consent, and the manifest that uninstall
reads. On Linux and macOS, `install.ps1` hands the selected release off to its
stamped shell script, forwarding the command directory, staging preference,
and PATH opt-out. The Windows script owns native Windows installation.

## Rules

- Keep the options, environment variables, precedence, channel rules, and
  release checks aligned across both scripts. A flag beats the environment
  and a version beats a channel.
- The channel rules are written three times — here in both scripts, in the
  Homebrew tap's `update-formula.yml` (`stable`, `beta`), and in the site
  Worker (`edge`, from the mirror's two aliases; `main`, from the main builds'
  repository's latest release). A change to one is a change to all of them.
- Everything runs inside `main` / `Install-Discobox`, called on the last line:
  a truncated download runs nothing, and `iex` leaves no preference behind.
  `install.ps1` never calls `exit`, which would close the caller's session.
- Both scripts are ASCII, asserted by `TestScriptsAreASCII`: Windows PowerShell
  5.1 reads a file with no byte order mark in the ANSI code page, so one em dash
  in a comment — the punctuation the rest of this repository's prose is written
  with — would make `install.ps1` unreadable to half its Windows users.
  `install.sh` is POSIX sh with BSD-compatible `sed` and `awk`, since macOS runs
  it; `install.ps1` runs under 5.1 and 7.
- `discobox admin uninstall` removes what a script leaves behind that it can
  recognize by name (`installerLeftovers` and `tempDirLeftovers` in
  `cli/internal/cli/uninstall.go`): install.ps1's replaced `discobox.exe.old`
  and `discobox.exe.<guid>.old`, a staged copy from Windows or a legacy shell
  install, and install.ps1's
  `discobox-install-<guid>` directory. It looks beside the running command, in
  `DISCOBOX_INSTALL_DIR`, and in the default install directories. A
  custom legacy destination is only found when the running command or the
  environment identifies it. The Unix install manager records its custom
  command links and recovers staging files from the managed paths.
- A handed-over installer that is not stamped for the tag it was asked for
  stops (`DISCOBOX_INSTALL_DELEGATED`) rather than handing over again.
- The API is parsed without jq, relying on each release carrying one
  `tag_name` and one `prerelease`, in either order, and on escaped quotes
  keeping release notes from matching. Pairing cannot see a release boundary,
  so a key the patterns missed would pair one release's tag with the next
  one's flag and misreport every release after it — a prerelease installed as
  the stable channel, with nothing erroring. The counts of the two keys are
  compared before pairing for exactly that: unequal means an answer this cannot
  read, and it refuses rather than installing something else.

## How it looks

Both scripts draw the console's mark and use its palette
(`cli/internal/tui/theme.go`), on the terms the console itself applies:

- **The mark is shading, not line art.** A terminal that cannot color it gets
  none of it rather than a monochrome smear — the same rule as `newLogo`. It
  needs 256 colors, a UTF-8 terminal, and 29 columns.
- **The art is generated**, never hand-copied, by
  `internal/cmd/discobox-installer-logo` from `cli/internal/tui/logo.json`:
  24-bit and nearest-xterm-256 variants, since neither script has lipgloss to
  downsample for it. `go generate ./pkg/installer` writes it between the
  `BEGIN generated logo` markers, so `task verify` fails on drift.
- **Both files stay ASCII.** sh carries the art as octal escapes for
  `printf %b`; PowerShell carries it as base64 it decodes at run time. The two
  decode to the same bytes, and a test asserts both.
- **Styling is off unless it is wanted.** A pipe, a redirected stream, a
  console with no virtual terminal sequences, `TERM=dumb`, and `NO_COLOR` all
  give plain sentences; `CLICOLOR_FORCE` or `FORCE_COLOR` turns it back on. The
  unstyled text is the same sentence, so nothing reads only in color.
- **Neither script writes its messages into a pipeline.** `install.sh` sends
  them to stderr, leaving stdout to whatever a caller is piping. `install.ps1`
  uses `Write-Host`, which goes to the host rather than down the pipeline —
  `2>` does not capture it, and `irm | iex` is unaffected either way.

## Tests

`installer_test.go` runs the real scripts against a fake mirror, release URL,
and Releases API, installing fake CLIs built from `testdata/fakediscobox`.
`install.ps1` runs under every PowerShell found: `pwsh` from the Nix shell
everywhere, and Windows PowerShell 5.1 as well on the Windows runner.
`DISCOBOX_INSTALL_SOURCES` and `DISCOBOX_INSTALL_API` are what point a script
at the fake; they are also how a private mirror would.
