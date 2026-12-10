package boot

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/provision"
)

// useMachineName points the machine's name files into dir, so no test names
// the host it runs on.
func useMachineName(t *testing.T, dir string) {
	t.Helper()
	savedHostname, savedHosts, savedKernel := hostnamePath, hostsPath, kernelHostnamePath
	t.Cleanup(func() { hostnamePath, hostsPath, kernelHostnamePath = savedHostname, savedHosts, savedKernel })
	if err := os.MkdirAll(filepath.Join(dir, "name"), 0o755); err != nil {
		t.Fatal(err)
	}
	hostnamePath = filepath.Join(dir, "name", "hostname")
	hostsPath = filepath.Join(dir, "name", "hosts")
	kernelHostnamePath = filepath.Join(dir, "name", "kernel-hostname")
}

// baseNamed gives the machine its base's name, as it boots on it: Debian's
// build tool's, in the file, the kernel and an /etc/hosts with no line for it.
func baseNamed(t *testing.T, hosts string) {
	t.Helper()
	for path, data := range map[string]string{
		hostnamePath:       "debuerreotype\n",
		hostsPath:          hosts,
		kernelHostnamePath: "debuerreotype\n",
	} {
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func readName(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// resolves reports whether hosts has a line naming name.
func resolves(hosts, name string) []string {
	var lines []string
	for _, line := range strings.Split(hosts, "\n") {
		fields := strings.Fields(line)
		for _, field := range fields[min(1, len(fields)):] {
			if field == name {
				lines = append(lines, line)
			}
		}
	}
	return lines
}

// wireProvisioned runs a machine's wiring at the agent's start for sbx_1,
// whose records say it is provisioned, so only what every wiring does runs.
// hosts is the /etc/hosts its machine booted on, with its base's name; an
// empty one places no files, and then each of before runs with a directory
// of the test's own before the wiring.
func wireProvisioned(t *testing.T, hosts string, before ...func(dir string)) {
	t.Helper()
	dir := t.TempDir()
	useRecords(t, dir)
	bootstrap := writeBootstrap(t, dir, "sbx_1")
	if err := (provision.Records{Dir: recordsDir}).RecordSandbox("sbx_1"); err != nil {
		t.Fatal(err)
	}
	b := &booter{run: func(name string, args ...string) error {
		t.Fatalf("ran %s %v on a sandbox already provisioned", name, args)
		return nil
	}}
	useMachineRoots(t, b)
	if hosts != "" {
		baseNamed(t, hosts)
	}
	for _, f := range before {
		f(dir)
	}
	if err := b.provisionMachine(slog.Default(), bootstrap, wiringAtAgentStart); err != nil {
		t.Fatalf("provision: %v", err)
	}
}

// A machine sandbox boots its base's /etc/hostname: no container runtime
// mounts the sandbox's name over it, as Docker does a container sandbox's. So
// the agent names its machine for its sandbox at every wiring, a sandbox
// already provisioned too, gives the name an /etc/hosts line so sudo and
// anything else resolving its own name finds it, and names the running kernel,
// since a machine is not restarted onto its first placement (#1599).
func TestAMachineIsNamedForItsSandbox(t *testing.T) {
	wireProvisioned(t, "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n")

	if got := readName(t, hostnamePath); got != "sbx-1\n" {
		t.Errorf("/etc/hostname = %q, want the sandbox's name", got)
	}
	if got := resolves(readName(t, hostsPath), "sbx-1"); len(got) != 1 || !strings.HasPrefix(got[0], "127.0.1.1\t") {
		t.Errorf("/etc/hosts lines naming sbx-1 = %q, want one at 127.0.1.1", got)
	}
	if got := readName(t, kernelHostnamePath); got != "sbx-1" {
		t.Errorf("running hostname = %q, want the sandbox's name", got)
	}
}

// A machine made from another's snapshot carries the other's name line in its
// /etc/hosts: it is replaced, so the machine no longer resolves the other's
// name as its own. Every other line, a provider's own among them, is kept.
func TestAMachineFromAnothersSnapshotDropsTheOthersName(t *testing.T) {
	wireProvisioned(t, "127.0.0.1\tlocalhost\n127.0.1.1\tsbx-other\n10.0.0.5\tmount.provider.example\n::1\tlocalhost ip6-localhost ip6-loopback\n")

	want := "127.0.0.1\tlocalhost\n127.0.1.1\tsbx-1\n10.0.0.5\tmount.provider.example\n::1\tlocalhost ip6-localhost ip6-loopback\n"
	if got := readName(t, hostsPath); got != want {
		t.Errorf("/etc/hosts = %q, want %q", got, want)
	}
}

func TestMachineHostsResolvesTheNameOnce(t *testing.T) {
	for _, tc := range []struct{ name, hosts, want string }{
		{"empty", "", "127.0.0.1\tlocalhost\n127.0.1.1\tsbx-1\n::1\tlocalhost ip6-localhost ip6-loopback\n"},
		{"after localhost", "127.0.0.1 localhost\n::1 localhost\n", "127.0.0.1 localhost\n127.0.1.1\tsbx-1\n::1 localhost\n"},
		{"no localhost", "::1 localhost", "127.0.1.1\tsbx-1\n::1 localhost\n"},
		{"every old name line goes", "127.0.1.1 a\n127.0.0.1 localhost\n127.0.1.1 b\n", "127.0.1.1\tsbx-1\n127.0.0.1 localhost\n"},
		{"comments kept", "# made by hand\n127.0.0.1 localhost\n", "# made by hand\n127.0.0.1 localhost\n127.0.1.1\tsbx-1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := machineHosts(tc.hosts, "sbx-1"); got != tc.want {
				t.Fatalf("machineHosts(%q) = %q, want %q", tc.hosts, got, tc.want)
			}
		})
	}
}

// A machine already named is left as it is: nothing is rewritten under the
// processes reading its files, and the running name is not set again.
func TestAMachineAlreadyNamedIsNotRewritten(t *testing.T) {
	dir := t.TempDir()
	useMachineName(t, dir)
	for path, data := range map[string]string{hostnamePath: "sbx-1\n", hostsPath: machineHosts("", "sbx-1"), kernelHostnamePath: "sbx-1\n"} {
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	paths := []string{hostnamePath, hostsPath, kernelHostnamePath}
	for _, path := range paths {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	nameMachine(slog.Default(), "sbx_1")
	for _, path := range paths {
		if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(old) {
			t.Errorf("%s was rewritten (%v)", path, err)
		}
	}
}

// A machine whose name cannot be written anywhere is still wired: a failed
// wiring powers the machine off, and one under its base's name works.
func TestAMachineThatCannotBeNamedIsStillWired(t *testing.T) {
	wireProvisioned(t, "", func(dir string) {
		hostnamePath = filepath.Join(dir, "no-such-dir", "hostname")
		hostsPath = filepath.Join(dir, "no-such-dir", "hosts")
		kernelHostnamePath = filepath.Join(dir, "no-such-dir", "kernel-hostname")
	})
}
