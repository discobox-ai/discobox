# shellcheck shell=sh
# Discobox: a shell rex restored after a restart is taken back before anything
# runs in it (ADR 26-12-12-338 §3). /etc/profile and zsh's zshenv source this
# first, so it starts no process until it knows the shell is a restored one: it
# names an exec and is still in rex's cgroup, which a launched terminal, and a
# shell nested in one, have left.
if [ -n "${DISCOBOX_EXEC_ID-}" ] && [ -r "/proc/$$/cgroup" ]; then
  _discobox_restored=
  while IFS= read -r _discobox_line; do
    case $_discobox_line in
    */discobox-rex-user.service) _discobox_restored=1 ;;
    esac
  done <"/proc/$$/cgroup"
  if [ -n "$_discobox_restored" ]; then
    # The status is the agent's to record: a takeover that failed, never a
    # harness that exited.
    _discobox_script=$(/usr/local/bin/discobox-sandbox-agent runner takeover) || exit 119
    _discobox_ok=true
    eval "$_discobox_script"
    /usr/local/bin/discobox-sandbox-agent runner confirm "$_discobox_ok" || exit 119
    unset _discobox_script _discobox_ok
  fi
  unset _discobox_restored _discobox_line
fi
