# Discobox: a shell rex restored after a restart is taken back before anything
# runs in it (ADR 26-12-12-338 §3). The POSIX hook says why each step is so.
if set -q DISCOBOX_EXEC_ID; and test -r /proc/$fish_pid/cgroup
    if string match -q '*/discobox-rex-user.service' </proc/$fish_pid/cgroup
        set -g _discobox_script (/usr/local/bin/discobox-sandbox-agent runner takeover --fish)
        or exit 119
        set -g _discobox_ok true
        printf '%s\n' $_discobox_script | source
        /usr/local/bin/discobox-sandbox-agent runner confirm $_discobox_ok
        or exit 119
        set -e _discobox_script
        set -e _discobox_ok
    end
end
