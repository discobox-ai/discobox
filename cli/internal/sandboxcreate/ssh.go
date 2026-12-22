package sandboxcreate

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sourceref"
	"golang.org/x/crypto/ssh"
)

func sourceSSH(ctx context.Context, remote string) *sandboxconfig.SourceSSH {
	host, user, explicitPort, ok := sourceref.SSHRemote(remote)
	if !ok || !sandboxconfig.SSHHostToken(host) || (user != "" && !sandboxconfig.SSHHostToken(user)) {
		return nil
	}
	args := []string{"-G"}
	if user != "" {
		args = append(args, "-l", user)
	}
	if explicitPort != "" {
		args = append(args, "-p", explicitPort)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// This reads the user's own configuration with OpenSSH's normal matching
	// rules, including Match exec. Restrict the repository-provided host to
	// literal host characters before exposing it to token expansion.
	//nolint:gosec // G204: The host and user are validated literal tokens and port comes from the parsed SSH URL.
	out, err := exec.CommandContext(ctx, "ssh", append(args, "--", host)...).Output()
	if err != nil {
		return nil
	}
	values := map[string]string{}
	for line := range strings.SplitSeq(string(out), "\n") {
		key, value, _ := strings.Cut(line, " ")
		if _, ok := values[key]; !ok {
			values[key] = value
		}
	}
	hostname := values["hostname"]
	port, err := strconv.Atoi(values["port"])
	if !sandboxconfig.SSHHostToken(hostname) || err != nil || port < 1 || port > 65535 {
		return nil
	}
	meta := &sandboxconfig.SourceSSH{Alias: host}
	if !strings.EqualFold(hostname, host) {
		meta.Hostname = hostname
	}
	if explicitPort == "" && port != 22 {
		meta.Port = port
	}
	if user == "" && sandboxconfig.SSHHostToken(values["user"]) {
		meta.User = values["user"]
	}
	lookup := hostname
	if port != 22 {
		lookup = fmt.Sprintf("[%s]:%d", hostname, port)
	}
	meta.KnownHosts = sourceKnownHosts(ctx, lookup, values["userknownhostsfile"], values["globalknownhostsfile"])
	if meta.Hostname == "" && meta.Port == 0 && meta.User == "" && len(meta.KnownHosts) == 0 {
		return nil
	}
	return meta
}

func sourceKnownHosts(ctx context.Context, host string, fileLists ...string) []string {
	home, _ := os.UserHomeDir()
	var keys []string
	for _, files := range fileLists {
		for _, file := range strings.Fields(files) {
			if relative, ok := strings.CutPrefix(filepath.ToSlash(file), "~/"); ok && home != "" {
				file = filepath.Join(home, relative)
			}
			if !filepath.IsAbs(file) {
				continue
			}
			out, err := exec.CommandContext(ctx, "ssh-keygen", "-F", host, "-f", file).Output()
			if err != nil {
				continue
			}
			for line := range strings.SplitSeq(string(out), "\n") {
				if _, _, _, _, _, err := ssh.ParseKnownHosts([]byte(line)); err == nil {
					keys = append(keys, line)
				}
			}
		}
	}
	return keys
}
