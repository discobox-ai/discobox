package bundle

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/pool-agent/handover"
	"github.com/discobox-ai/discobox/proxy"
)

// The pool bundle's tree loads (every provision.yaml valid, every feature's
// requirement in it), with the binaries the build copies beside the
// features in place, and its units read the files a maker places at the
// paths this package names.
func TestThePoolBundleLoads(t *testing.T) {
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, provisionspec.FeaturesDir), os.DirFS("features")); err != nil {
		t.Fatal(err)
	}
	// What the Dockerfile's bundle stage copies in from the build.
	for _, binary := range []string{
		"pool-agent/discobox-pool-agent",
		"pool-builder/bin/discobox-pool-runc",
		"pool-builder/bin/buildkitd",
		"pool-builder/bin/registry",
	} {
		path := filepath.Join(root, provisionspec.FeaturesDir, binary)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("binary"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	features, err := provisionspec.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, feature := range features {
		names = append(names, feature.Name)
	}
	if got := strings.Join(names, " "); got != "pool-agent pool-builder pool-builder-units" {
		t.Fatalf("features = %s", got)
	}

	for _, feature := range features {
		var dependency string
		switch feature.Name {
		case "pool-agent":
			dependency = "pool-builder-units"
		case "pool-builder":
			dependency = "pool-agent"
		default:
			continue
		}
		if !slices.Contains(feature.Spec.Requires, dependency) {
			t.Errorf("%s must wait for %s", feature.Name, dependency)
		}
	}
	unit, err := os.ReadFile(filepath.Join("features", "pool-agent", "systemd", AgentTemplate))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"DISCOBOX_POOL_BOOTSTRAP_FILE=" + BootstrapFile, "EnvironmentFile=-" + EnvironmentFile, "Type=notify"} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("the agent's unit does not say %s", want)
		}
	}
}

// Starting the agent as a systemd service must not lose the proxy injected
// into PID 1 by an outer sandbox. Keep the unit's opt-in aligned with the
// upstream transports, including both cases and the trust needed for MITM.
func TestPoolAgentInheritsUpstreamEnvironment(t *testing.T) {
	unit, err := os.ReadFile(filepath.Join("features", "pool-agent", "systemd", AgentTemplate))
	if err != nil {
		t.Fatal(err)
	}
	passed := map[string]bool{}
	for line := range strings.SplitSeq(string(unit), "\n") {
		if value, ok := strings.CutPrefix(line, "PassEnvironment="); ok {
			for _, name := range strings.Fields(value) {
				passed[name] = true
			}
		}
	}
	want := append([]string{"NO_PROXY", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"}, proxy.UpstreamProxyEnvVars...)
	for _, name := range want {
		if !passed[name] {
			t.Errorf("pool agent loses inherited %s at the systemd boundary", name)
		}
		delete(passed, name)
	}
	if len(passed) != 0 {
		t.Errorf("pool agent inherits unrelated environment variables: %v", passed)
	}
}

// The slots' units are the pool-agent feature's templates, and the agent's is
// the one that reads the bootstrap; the unit a socket starts is laid beside
// them.
func TestSlotUnitsAreTheFeaturesTemplates(t *testing.T) {
	for _, slot := range Slots {
		for unit, template := range map[string]string{AgentUnit(slot): AgentTemplate, ProxyUnit(slot): ProxyTemplate} {
			if prefix, _, _ := strings.Cut(unit, "@"); !strings.HasPrefix(template, prefix+"@.") {
				t.Errorf("%s is not an instance of %s", unit, template)
			}
		}
	}
	for _, unit := range []string{AgentTemplate, ProxyTemplate, UnitsTemplate} {
		data, err := os.ReadFile(filepath.Join("features", "pool-agent", "systemd", unit))
		if err != nil {
			t.Fatalf("%s is not the pool-agent feature's: %v", unit, err)
		}
		if unit == AgentTemplate && !strings.Contains(string(data), BootstrapFile) {
			t.Fatalf("%s does not read %s", unit, BootstrapFile)
		}
	}
}

// An agent that stops, drains or hands over leaves the builder running: no
// builder unit binds itself to an agent's unit, or wants one, which would
// start a slot the pool does not run. Each is ordered after the agent of
// either slot, which renders its configuration.
func TestAgentRestartLeavesBuilderRunning(t *testing.T) {
	for _, name := range []string{"discobox-buildkit-mediator", "discobox-buildkitd", "discobox-registry"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("features", "pool-builder-units", "systemd", name+".service"))
			if err != nil {
				t.Fatal(err)
			}
			after := map[string]bool{}
			for line := range strings.SplitSeq(string(data), "\n") {
				key, value, ok := strings.Cut(line, "=")
				if !ok {
					continue
				}
				for _, unit := range strings.Fields(value) {
					if !strings.HasPrefix(unit, "discobox-pool-agent") {
						continue
					}
					switch key {
					case "Requires", "BindsTo", "PartOf", "Wants", "Requisite":
						t.Errorf("%s=%s ties the builder to an agent", key, unit)
					case "After":
						after[unit] = true
					}
				}
			}
			for _, unit := range AgentUnits() {
				if !after[unit] {
					t.Errorf("not ordered after %s", unit)
				}
			}
		})
	}
}

// Every unit that carries a sandbox's traffic loads the in-machine rule set
// before it starts, and does not start without it: a reboot clears the
// kernel's tables, and these units do not wait on the agent's start (ADR
// 26-11-11-080 §9). The agent's own unit is the one exempt.
func TestSandboxTrafficUnitsLoadTheInMachineFence(t *testing.T) {
	const pre = "ExecStartPre=/usr/local/bin/discobox-pool-agent in-machine-fence"
	for _, unit := range []string{
		filepath.Join("features", "pool-agent", "systemd", ProxyTemplate),
		filepath.Join("features", "pool-builder-units", "systemd", "discobox-buildkitd.service"),
		filepath.Join("features", "pool-builder-units", "systemd", "discobox-buildkit-mediator.service"),
		filepath.Join("features", "pool-builder-units", "systemd", "discobox-registry.service"),
	} {
		data, err := os.ReadFile(unit)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{pre, "Environment=DISCOBOX_POOL_BOOTSTRAP_FILE=" + BootstrapFile, "StartLimitIntervalSec=0"} {
			if !strings.Contains(string(data), "\n"+want+"\n") {
				t.Errorf("%s lacks %q: it loads the in-machine fence before it starts, from the bootstrap the agent reads, and is retried for good", unit, want)
			}
		}
	}
	matches, err := filepath.Glob(filepath.Join("features", "*", "systemd", "*.service"))
	if err != nil {
		t.Fatal(err)
	}
	// The agent's, the units service's (which runs only `units start`), and
	// the four above.
	if len(matches) != 6 {
		t.Errorf("units = %v: a new one that carries a sandbox's traffic loads the in-machine fence too", matches)
	}
}

// An agent or proxy is started again whatever it exits with, but for the
// status a drain ends with: where systemd holds none of its listeners,
// nothing else would start it.
func TestSlotUnitsRestartButForADrain(t *testing.T) {
	for _, unit := range []string{AgentTemplate, ProxyTemplate} {
		data, err := os.ReadFile(filepath.Join("features", "pool-agent", "systemd", unit))
		if err != nil {
			t.Fatal(err)
		}
		drained := strconv.Itoa(handover.DrainedExitCode)
		for _, want := range []string{"Restart=always", "RestartPreventExitStatus=" + drained, "SuccessExitStatus=" + drained} {
			if !strings.Contains(string(data), "\n"+want+"\n") {
				t.Errorf("%s lacks %q", unit, want)
			}
		}
	}
}

// The two slots exclude each other through the run directory's lock files,
// so neither unit sets an option that gives it a /run of its own (a mount
// namespace) or removes part of the shared one as it stops
// (RuntimeDirectory=).
func TestSlotUnitsShareTheRunDirectory(t *testing.T) {
	isolating := []string{"PrivateTmp=", "PrivateMounts=", "ProtectSystem=", "RuntimeDirectory=", "TemporaryFileSystem=", "RootDirectory=", "RootImage=", "BindPaths=", "InaccessiblePaths=", "ReadOnlyPaths="}
	for _, unit := range []string{AgentTemplate, ProxyTemplate} {
		data, err := os.ReadFile(filepath.Join("features", "pool-agent", "systemd", unit))
		if err != nil {
			t.Fatal(err)
		}
		for _, option := range isolating {
			if strings.Contains(string(data), "\n"+option) {
				t.Errorf("%s sets %s: the slot would not share the run directory its locks are in", unit, option)
			}
		}
	}
}

// The registry image the bundle copies from is named by digest. BuildKit asks
// the registry what a tag points to on every build, even when the builder
// already has the image, and ECR Public limits how often an address may ask.
func TestTheRegistryImageIsPinnedByDigest(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	pinned := regexp.MustCompile(`^\S+:[^@\s]+@sha256:[0-9a-f]{64}$`)
	found := false
	for line := range strings.SplitSeq(string(data), "\n") {
		for _, field := range strings.Fields(line) {
			image, ok := strings.CutPrefix(field, "--from=")
			if !ok || !strings.Contains(image, "/library/registry:") {
				continue
			}
			found = true
			if !pinned.MatchString(image) {
				t.Errorf("COPY --from=%s names the image by tag alone, want tag@sha256:<digest>", image)
			}
		}
	}
	if !found {
		t.Fatal("the Dockerfile copies nothing from the registry image")
	}
}
