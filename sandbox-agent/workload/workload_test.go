package workload

import (
	"os"
	"path/filepath"
	"testing"
)

// The reserve is an eighth of the box's memory, at least 512 MiB and at most
// 2 GiB; a box whose cap would be 512 MiB or less gets none (ADR 26-12-12-200
// §3). The terminals' limit is half the reserve (§6).
func TestPlan(t *testing.T) {
	for name, tc := range map[string]struct {
		memory                    int64
		reserve, cap, terminalCap int64
	}{
		"an archil box with no size": {2 * gib, 512 * mib, 1536 * mib, 256 * mib},
		"8 GiB":                      {8 * gib, gib, 7 * gib, 512 * mib},
		"32 GiB":                     {32 * gib, 2 * gib, 30 * gib, gib},
		"past 16 GiB, at the top":    {64 * gib, 2 * gib, 62 * gib, gib},
		"a guest's MemTotal":         {8144388 * 1024, 8144388 * 1024 / 8, 8144388 * 1024 * 7 / 8, 8144388 * 1024 / 16},
		"1 GiB, too small":           {gib, 512 * mib, 0, 0},
		"just over 1 GiB":            {gib + 4096, 512 * mib, 512*mib + 4096, 256 * mib},
		"unknown":                    {0, 512 * mib, 0, 0},
	} {
		got := Plan(tc.memory)
		if got.Memory != tc.memory || got.Reserve != tc.reserve || got.Cap != tc.cap || got.Terminals != tc.terminalCap {
			t.Errorf("%s: Plan(%d) = %+v, want reserve %d, cap %d, terminals %d", name, tc.memory, got, tc.reserve, tc.cap, tc.terminalCap)
		}
	}
}

type fakeBox struct {
	t                         *testing.T
	cgroup, proc, containerAt string
}

func newFakeBox(t *testing.T, machine bool, initGroup string) fakeBox {
	t.Helper()
	root := t.TempDir()
	box := fakeBox{t: t, cgroup: filepath.Join(root, "cgroup"), proc: filepath.Join(root, "proc"), containerAt: filepath.Join(root, "container")}
	box.write(filepath.Join(box.cgroup, "cgroup.controllers"), "memory\n")
	if !machine {
		box.write(filepath.Join(box.cgroup, "cgroup.type"), "domain\n")
		box.write(box.containerAt, "docker\n")
	}
	box.write(filepath.Join(box.proc, "meminfo"), "MemTotal:        8144388 kB\nMemFree: 1 kB\n")
	box.write(filepath.Join(box.proc, "1", "cgroup"), "0::"+initGroup+"\n")
	return box
}

func (b fakeBox) write(path, content string) {
	b.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		b.t.Fatal(err)
	}
}

// The box's memory is a machine's MemTotal, a container's own limit, or for a
// container with none, MemTotal where it runs (§4).
func TestBoxMemory(t *testing.T) {
	const total = 8144388 * 1024
	machine := newFakeBox(t, true, "/init.scope")
	if got := BoxMemory(machine.cgroup, machine.proc, machine.containerAt); got != total {
		t.Errorf("machine: %d, want MemTotal %d", got, total)
	}

	limited := newFakeBox(t, false, "/init.scope")
	limited.write(filepath.Join(limited.cgroup, "memory.max"), "4294967296\n")
	if got := BoxMemory(limited.cgroup, limited.proc, limited.containerAt); got != 4*gib {
		t.Errorf("container with a limit: %d, want %d", got, 4*gib)
	}

	unlimited := newFakeBox(t, false, "/init.scope")
	unlimited.write(filepath.Join(unlimited.cgroup, "memory.max"), "max\n")
	if got := BoxMemory(unlimited.cgroup, unlimited.proc, unlimited.containerAt); got != total {
		t.Errorf("container with no limit: %d, want MemTotal %d", got, total)
	}

	// One sharing its host's cgroup namespace reads its own root's limit.
	shared := newFakeBox(t, false, "/docker/c1/init.scope")
	shared.write(filepath.Join(shared.cgroup, "memory.max"), "max\n")
	shared.write(filepath.Join(shared.cgroup, "docker", "c1", "memory.max"), "2147483648\n")
	if got := BoxMemory(shared.cgroup, shared.proc, shared.containerAt); got != 2*gib {
		t.Errorf("container in its host's namespace: %d, want %d", got, 2*gib)
	}

	// A limit above where it runs is no smaller than MemTotal.
	above := newFakeBox(t, false, "/init.scope")
	above.write(filepath.Join(above.cgroup, "memory.max"), "68719476736\n")
	if got := BoxMemory(above.cgroup, above.proc, above.containerAt); got != total {
		t.Errorf("container limit above MemTotal: %d, want %d", got, total)
	}
}

// Only the agent in its own slice caps, contains or unprotects: anywhere else
// its children are where they would be put.
func TestAgentGroup(t *testing.T) {
	for text, want := range map[string]bool{
		"0::/discobox.slice/discobox-sandbox-agent.service\n":           true,
		"0::/docker/c1/discobox.slice/discobox-sandbox-agent.service\n": true,
		"0::/system.slice/discobox-sandbox-agent.service\n":             false,
		"0::/discobox.slice/dbus.service\n":                             false,
		"0::/user.slice/user-1000.slice/session-1.scope\n":              false,
		"12:memory:/discobox.slice/discobox-sandbox-agent.service\n":    false,
		"": false,
	} {
		if _, got := agentGroup(text); got != want {
			t.Errorf("agentGroup(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestParsePIDs(t *testing.T) {
	got := parsePIDs("12\n345\n\nnot\n0\n")
	if len(got) != 2 || got[0] != 12 || got[1] != 345 {
		t.Fatalf("parsePIDs = %v", got)
	}
}
