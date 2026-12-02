#!/bin/sh
# Write a Homebrew formula for a released discobox tag.
#
# Usage: scripts/brew-formula.sh [--beta | --edge | --main | --dev] <tag> [repo] [output]
#
# Four formulae come out of here, from the same assets and the same rules (ADR
# 0105 §4, ADR 26-11-18-919 §1):
#
#   discobox       the stable channel, installed as `discobox`
#   discobox-beta  the beta channel (--beta), installed as `discobox-beta`,
#                  with `discobox-dev` beside it, the command's old name
#   discobox-edge  the edge channel (--edge), installed as `discobox-edge`
#   discobox-main  the main channel (--main), installed as `discobox-main`,
#                  read from discobox-ai/discobox-main unless repo says otherwise
#
# They are separate formulae rather than one with a version switch because
# Homebrew refuses to link two formulae that install the same file, and the
# point of the other channels is being able to hold them beside stable. So each
# installs its command under its own name; the CLI reads that name off argv[0]
# and calls itself by it.
#
# The beta formula was called discobox-dev (ADR 26-11-16-249 renamed it). The
# tap renames an installed keg through its formula_renames.json, and until its
# update workflow asks for --beta, --dev still writes the discobox-dev formula
# it asks for today.
#
# Generated rather than hand-edited because the checksums have to be of the
# assets the release actually uploaded — a formula with a stale sha256 fails for
# every user at once. The assets are downloaded and hashed here for that reason:
# what a user gets is what is verified, not a local rebuild of it.
#
# Run by `task brew:formula` and by the tap's own update workflow, which is why
# it is a script rather than a Taskfile heredoc: the tap updates itself from
# this repository's public releases and needs no credential to do it, so it
# cannot reach into a Taskfile that assumes a Go toolchain.
set -eu

channel=stable
case "${1:-}" in
  --beta) channel=beta; shift ;;
  --edge) channel=edge; shift ;;
  --main) channel=main; shift ;;
  --dev) channel=dev; shift ;;
esac

tag="${1:-}"
# Main builds are released into a repository of their own (ADR 26-11-16-249 §4).
default_repo=discobox-ai/discobox
if [ "$channel" = main ]; then default_repo=discobox-ai/discobox-main; fi
repo="${2:-$default_repo}"

case "$tag" in
  v*) ;;
  *) echo "brew-formula: expected a v* tag, got '${tag}'" >&2; exit 1 ;;
esac
# A main build is the main formula's alone, and the main formula takes nothing
# else: a release in discobox-main's formula, or a main build in edge's, would
# be a channel serving what it does not track.
case "$channel:$tag" in
  main:*-main.*) ;;
  main:*) echo "brew-formula: --main expects a main build's tag (vX.Y.Z-main.N.gSHA), got '${tag}'" >&2; exit 1 ;;
  *:*-main.*) echo "brew-formula: '${tag}' is a main build, which only --main writes" >&2; exit 1 ;;
esac
version="${tag#v}"

# Everything that differs between the channels, decided once. alias is a
# second command the formula links to the same binary; tracks is what the
# channel's caveats say it installs.
alias=""
case "$channel" in
  beta)
    class=DiscoboxBeta
    cmdname=discobox-beta
    alias=discobox-dev
    desc="Sandboxed development environments for coding agents (beta channel)"
    tracks="the beta channel: the newest vX.Y.Z release, which has not
      necessarily been marked stable"
    default_out=build/discobox-beta.rb
    ;;
  edge)
    class=DiscoboxEdge
    cmdname=discobox-edge
    desc="Sandboxed development environments for coding agents (edge channel)"
    tracks="the edge channel: the newest release of any kind, including the
      -alpha, -beta and -rc builds cut to try a change before it becomes a
      release"
    default_out=build/discobox-edge.rb
    ;;
  main)
    class=DiscoboxMain
    cmdname=discobox-main
    desc="Sandboxed development environments for coding agents (main channel)"
    tracks="the main channel: the newest build of the main branch"
    default_out=build/discobox-main.rb
    ;;
  dev)
    class=DiscoboxDev
    cmdname=discobox-dev
    desc="Sandboxed development environments for coding agents (beta channel)"
    tracks="the beta channel: the newest vX.Y.Z release, which has not
      necessarily been marked stable"
    default_out=build/discobox-dev.rb
    ;;
  *)
    class=Discobox
    cmdname=discobox
    desc="Sandboxed development environments for coding agents"
    default_out=build/discobox.rb
    ;;
esac
out="${3:-$default_out}"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

for asset in discobox-darwin-arm64 discobox-linux-amd64 discobox-linux-arm64; do
  gh release download "$tag" --repo "$repo" --pattern "$asset" --dir "$work"
done

sha() { sha256sum "$work/$1" | cut -d' ' -f1; }

# The paragraphs about holding a channel beside stable, which only the other
# formulae have anything to say about (ADR 26-11-18-919 §5). Written here so the
# caveats heredoc below stays one block for every channel.
beside=""
if [ "$channel" != stable ]; then
  beside="      This is $tracks.
      Install it beside \"discobox\" and run it as \"$cmdname\".

      Every channel shares one state directory, one configuration, and one
      server stage, so their servers cannot run at the same time — that is
      deliberate, and whichever you start second will say so. Stop one before
      starting another.

"
fi
# Edge and main run ahead of stable, so going back from them is a downgrade:
# the database a newer server migrated forward is what an older one starts on
# (ADR 26-11-16-249 Consequences).
case "$channel" in
  edge | main)
    beside="$beside      Going back to an older channel is a downgrade. An older command does not
      touch a newer server that is already running, but once that server
      stops, the older command starts its own older server against a database
      the newer one may have migrated forward.

"
    ;;
esac
if [ "$channel" = main ]; then
  beside="$beside      Main builds are deleted after fourteen days. \"brew upgrade $cmdname\"
      moves to the newest one; reinstalling a build that has been deleted fails
      to download it.

"
fi
# The old command name, linked to the same binary so a script that runs it
# keeps working; the CLI says what replaced it when run that way.
link=""
if [ -n "$alias" ]; then
  link="
    bin.install_symlink \"$cmdname\" => \"$alias\""
fi

mkdir -p "$(dirname "$out")"
cat > "$out" <<FORMULA
# Generated by discobox-ai/discobox's scripts/brew-formula.sh from $repo $tag. Do not edit by hand.
class $class < Formula
  desc "$desc"
  homepage "https://github.com/discobox-ai/discobox"
  version "$version"
  license "Apache-2.0"

  on_macos do
    # Apple Silicon only. ADR 0062 defers Intel Macs and assemble-guest-image
    # refuses non-arm64, so an Intel binary would install and then fail at the
    # first pool.
    on_arm do
      url "https://github.com/$repo/releases/download/$tag/discobox-darwin-arm64"
      sha256 "$(sha discobox-darwin-arm64)"
    end
  end

  on_linux do
    on_intel do
      url "https://github.com/$repo/releases/download/$tag/discobox-linux-amd64"
      sha256 "$(sha discobox-linux-amd64)"
    end
    on_arm do
      url "https://github.com/$repo/releases/download/$tag/discobox-linux-arm64"
      sha256 "$(sha discobox-linux-arm64)"
    end
  end

  def install
    bin.install Dir["discobox-*"].first => "$cmdname"$link
  end

  def caveats
    <<~EOS
$beside      This installs the client. The Discobox server is a separate program,
      downloaded on demand the first time something needs one locally and kept
      under your state directory by version. It is checked against the SHA-256
      this release was cut with, which is carried inside this binary; run
      "$cmdname admin server stage" to fetch it in advance, or
      "$cmdname admin server manifest" to see exactly what it would fetch.
    EOS
  end

  test do
    # Proves both that the binary runs on the platform it was installed for —
    # what a cross-compiled release most plausibly gets wrong — and that it is
    # the version this formula claims.
    assert_match version.to_s, shell_output("#{bin}/$cmdname --version")
  end
end
FORMULA
echo "wrote $out for $tag"
