package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
)

func TestLoadReadsIdentityFromFileOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sandbox.json")
	if err := os.WriteFile(path, []byte(`{
		"apiVersion": "discobox.ai/sandbox/v1",
		"sandboxId": "sandbox-file",
		"provider": {
			"kind": "discobox-pool",
			"projectId": "project-file",
			"poolId": "pool-file",
			"publicKeys": {
				"controlPlane": "`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"
			}
		}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Identity.ProjectID != "project-file" {
		t.Fatalf("project id = %q", cfg.Identity.ProjectID)
	}
	if cfg.Identity.SandboxID != "sandbox-file" {
		t.Fatalf("sandbox id = %q", cfg.Identity.SandboxID)
	}
	if cfg.ListenAddress != ":3003" {
		t.Fatalf("listen address = %q", cfg.ListenAddress)
	}
}

func TestLoadDecodesTheOneResolvedHarness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sandbox.json")
	if err := os.WriteFile(path, []byte(`{
		"apiVersion": "discobox.ai/sandbox/v1",
		"sandboxId": "sandbox-1",
		"provider": {
			"kind": "discobox-pool",
			"projectId": "project-1",
			"poolId": "pool-1",
			"publicKeys": {
				"controlPlane": "`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"
			}
		},
		"harnessMode": "run",
		"env": {
			"BASE": "sandbox"
		},
		"prompt": ["fix", "the bug"],
		"harness": {
			"id": "claude",
			"name": "Claude",
			"runCommand": ["claude"],
			"configCommand": ["configure-claude"]
		},
		"files": [{"path": ".claude.json", "content": "{}"}]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Harness.ID != "claude" || len(cfg.Harness.Files) != 1 {
		t.Fatalf("harness = %#v, want claude with one file", cfg.Harness)
	}
	// A bootstrap written before configure was removed still names a harness
	// mode and a configure command (ADR 26-11-02-152); both are ignored, and
	// the harness runs its run command.
	if len(cfg.Harness.Command) != 1 || cfg.Harness.Command[0] != "claude" {
		t.Fatalf("harness command = %#v, want the run command", cfg.Harness.Command)
	}
	if cfg.Env["BASE"] != "sandbox" {
		t.Fatalf("env = %#v, want sandbox config env", cfg.Env)
	}
	if len(cfg.Prompt) != 2 || cfg.Prompt[0] != "fix" || cfg.Prompt[1] != "the bug" {
		t.Fatalf("prompt = %#v, want [fix, the bug]", cfg.Prompt)
	}
}

// sandbox.json is the static bootstrap: the pool's key in it is what a
// runtime-config delivery is verified by, and naming one is what makes the
// sandbox wait for its first document (ADR 26-10-08-127 §§3, 6). Where the pool
// is comes with it.
func TestConfigFromEffectiveReadsThePoolKeyAndEndpoints(t *testing.T) {
	pool := &sandboxconfig.PoolEndpoints{Proxy: "https://pool:17080"}
	cfg := configFromEffective(sandboxconfig.Config{Provider: sandboxconfig.Provider{
		PublicKeys: map[string]string{sandboxconfig.ControlPlanePublicKeyName: "cp", sandboxconfig.PoolPublicKeyName: " pool "},
		Pool:       pool,
	}})
	if cfg.ControlPlanePublicKey != "cp" || cfg.PoolPublicKey != "pool" || cfg.Pool != pool || !cfg.AwaitsRuntimeConfig {
		t.Fatalf("config = %+v", cfg)
	}
	if bare := configFromEffective(sandboxconfig.Config{}); bare.PoolPublicKey != "" || bare.AwaitsRuntimeConfig {
		t.Fatalf("a bootstrap with no pool key: %+v", bare)
	}
}

func TestLoadDerivesExecDefaultsFromEffectiveConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sandbox.json")
	if err := os.WriteFile(path, []byte(`{
		"apiVersion": "discobox.ai/sandbox/v1",
		"sandboxId": "sandbox-1",
		"provider": {
			"kind": "discobox-pool",
			"projectId": "project-1",
			"poolId": "pool-1",
			"publicKeys": {
				"controlPlane": "`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"
			}
		},
		"sources": [
			{"slug": "primary", "target": "/workspace/project"}
		],
		"user": {
			"name": "darren",
			"uid": 1000,
			"gid": 1001,
			"homeDirectory": "/home/darren"
		}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ExecDefaults.Workdir != "/workspace/project" {
		t.Fatalf("exec default workdir = %q", cfg.ExecDefaults.Workdir)
	}
	if cfg.ExecDefaults.Username != "darren" || cfg.ExecDefaults.HomeDirectory != "/home/darren" || cfg.ExecDefaults.UID == nil || *cfg.ExecDefaults.UID != 1000 || cfg.ExecDefaults.GID == nil || *cfg.ExecDefaults.GID != 1001 {
		t.Fatalf("exec default user = %#v", cfg.ExecDefaults)
	}
	// A start directory the create named inside the source is where an exec
	// that names none starts (ADR 26-10-15-664 §3).
	started := execDefaultsFromEffective(sandboxconfig.Config{Sources: []sandboxconfig.Source{
		{Slug: "primary", Target: "/workspace/project", WorkingDirectory: "/workspace/project/cmd/tool"},
	}})
	if started.Workdir != "/workspace/project/cmd/tool" || started.SourceRoot != "/workspace/project" {
		t.Fatalf("exec defaults with a start directory = %q in %q", started.Workdir, started.SourceRoot)
	}

}

// validTestConfig is the minimum a sandbox manifest must carry to validate.
func validTestConfig() Config {
	return Config{
		Identity:              Identity{ProjectID: "proj_test000000001", SandboxID: "sbx_test0000000001"},
		ControlPlanePublicKey: "ssh-ed25519 AAAAtest",
	}
}

// TestValidateAcceptsACommandlessHarness: the control plane can name a harness
// without naming a command, which means the run user's login shell — the only
// thing the sandbox itself can resolve (ADR 0025 §2).
func TestValidateAcceptsACommandlessHarness(t *testing.T) {
	cfg := validTestConfig()
	cfg.Harness = Harness{ID: "harness_shell0000001", Name: "Shell"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate commandless harness: %v", err)
	}
}

// TestValidateRejectsABlankHarnessCommand keeps the malformed case rejected: a
// declared command that says nothing is not the same as declaring none.
func TestValidateRejectsABlankHarnessCommand(t *testing.T) {
	cfg := validTestConfig()
	cfg.Harness = Harness{ID: "harness_shell0000001", Name: "Shell", Command: []string{"  "}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected a blank harness command to be rejected")
	}
}

// The skills a sandbox was created with are read from sandbox.json, base64
// content and all, for the first launch to install (ADR 26-10-09-395 §3).
func TestLoadReadsTheSandboxsSkills(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sandbox.json")
	if err := os.WriteFile(path, []byte(`{
		"apiVersion": "discobox.ai/sandbox/v1",
		"sandboxId": "sandbox-file",
		"provider": {
			"kind": "discobox-pool",
			"projectId": "project-file",
			"poolId": "pool-file",
			"publicKeys": {
				"controlPlane": "`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"
			}
		},
		"skills": {"foo": {"skill": "# foo", "files": [{"path": "run.sh", "content": "`+base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\n"))+`", "executable": true}]}}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	foo := cfg.Skills["foo"]
	if foo.Skill != "# foo" || len(foo.Files) != 1 || string(foo.Files[0].Content) != "#!/bin/sh\n" || !foo.Files[0].Executable {
		t.Fatalf("skills = %#v, want foo with its executable script", cfg.Skills)
	}
}

// The bootstrap says whether the agent serves its API over TLS, its pool's
// setting (ADR 26-10-29-481 §3); one that says nothing serves plain HTTP.
func TestLoadReadsWhetherTheAgentServesTLS(t *testing.T) {
	for _, tc := range []struct {
		runtime string
		want    bool
	}{
		{runtime: `{"listenAddress": ":3003"}`},
		{runtime: `{"listenAddress": ":3003", "tls": true}`, want: true},
	} {
		path := filepath.Join(t.TempDir(), "sandbox.json")
		if err := os.WriteFile(path, []byte(`{
			"apiVersion": "discobox.ai/sandbox/v1",
			"sandboxId": "sandbox-file",
			"agentRuntime": `+tc.runtime+`,
			"provider": {
				"kind": "discobox-pool",
				"projectId": "project-file",
				"poolId": "pool-file",
				"publicKeys": {"controlPlane": "`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"}
			}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("load %s: %v", tc.runtime, err)
		}
		if cfg.TLS != tc.want {
			t.Errorf("runtime %s: TLS = %t, want %t", tc.runtime, cfg.TLS, tc.want)
		}
	}
}

// The agent bundle declares the sandbox.json versions its agent reads, from
// which its pool chooses the one it writes (ADR 26-11-24-519 §1), and the
// agent reads exactly those: every value the label lists loads, and a value
// it does not list is refused.
func TestTheAgentBundleDeclaresWhatTheAgentReads(t *testing.T) {
	labels := agentBundleLabels(t)
	declared, err := sandboxconfig.AgentReads(labels)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := labels[sandboxconfig.AgentReadsLabel]; !ok || !slices.Equal(declared, sandboxconfig.ReadAPIVersions) {
		t.Fatalf("the agent bundle declares %q (labels %v), and the agent reads %q", declared, labels, sandboxconfig.ReadAPIVersions)
	}
	if want := []string{"discobox.ai/sandbox/v1", "discobox.dev/sandbox/v1"}; !slices.Equal(declared, want) {
		t.Errorf("the agent reads %q, want %q", declared, want)
	}
	for _, version := range append(declared, "discobox.ai/sandbox/v2") {
		path := filepath.Join(t.TempDir(), "sandbox.json")
		if err := os.WriteFile(path, []byte(`{
			"apiVersion": "`+version+`",
			"sandboxId": "sandbox-file",
			"provider": {
				"kind": "discobox-pool",
				"projectId": "project-file",
				"poolId": "pool-file",
				"publicKeys": {
					"controlPlane": "`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"
				}
			}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		if reads := slices.Contains(declared, version); reads != (err == nil) {
			t.Errorf("apiVersion %s: load error %v, and the bundle declares reading it: %t", version, err, reads)
		}
	}
}

// agentBundleLabels is the LABELs sandbox-agent/Dockerfile's agent stage
// sets, as a build of it labels the bundle.
func agentBundleLabels(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{}
	inAgent := false
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if fields := strings.Fields(line); len(fields) > 0 && strings.EqualFold(fields[0], "FROM") {
			inAgent = len(fields) == 4 && strings.EqualFold(fields[2], "AS") && fields[3] == "agent"
			continue
		}
		rest, ok := strings.CutPrefix(line, "LABEL ")
		if !inAgent || !ok {
			continue
		}
		key, value, ok := strings.Cut(rest, "=")
		if !ok || len(value) < 2 || value[0] != '\'' || value[len(value)-1] != '\'' {
			t.Fatalf("the agent stage's %q is not LABEL key='value'", line)
		}
		labels[key] = value[1 : len(value)-1]
	}
	if len(labels) == 0 {
		t.Fatal("sandbox-agent/Dockerfile's agent stage sets no label")
	}
	return labels
}

// The credential declaration comes from the harness's own credentialFiles and
// credentialSettings. A sandbox.json an earlier release rendered declares them
// only in saveBack, and the agent reads them from there, nothing else of
// saveBack, so the box's credential documents still resolve to sentinels
// rather than being written as literal files (the sponsor's decision on PR
// #2639).
func TestLoadReadsTheCredentialDeclarationFromEitherShape(t *testing.T) {
	setting := `{"path": ".claude/.credentials.json", "format": "json", "fields": {"claudeAiOauth.accessToken": "secret"}}`
	for _, tc := range []struct {
		name, harness string
		want          []string
	}{
		{"this release's", `"credentialFiles": [".claude/.credentials.json"], "credentialSettings": [` + setting + `]`, []string{".claude/.credentials.json"}},
		{"an earlier release's, in saveBack", `"saveBack": {"version": 1, "watch": [".claude.json"], "exportCommand": ["node", "export.cjs"], "providers": [], "settings": [], "credentialFiles": [".claude/.credentials.json"], "credentialSettings": [` + setting + `]}`, []string{".claude/.credentials.json"}},
		{"its own over saveBack's", `"credentialFiles": [".claude/.credentials.json"], "credentialSettings": [` + setting + `], "saveBack": {"credentialFiles": [".other.json"]}`, []string{".claude/.credentials.json"}},
		{"none", ``, nil},
	} {
		path := filepath.Join(t.TempDir(), "sandbox.json")
		harness := `"id": "claude", "name": "Claude", "runCommand": ["claude"]`
		if tc.harness != "" {
			harness += ", " + tc.harness
		}
		if err := os.WriteFile(path, []byte(`{
			"apiVersion": "discobox.ai/sandbox/v1",
			"sandboxId": "sandbox-1",
			"provider": {"kind": "discobox-pool", "projectId": "project-1", "poolId": "pool-1",
				"publicKeys": {"controlPlane": "`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"}},
			"harness": {`+harness+`}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("%s: load: %v", tc.name, err)
		}
		if !slices.Equal(cfg.Harness.CredentialFiles, tc.want) {
			t.Errorf("%s: credentialFiles = %v, want %v", tc.name, cfg.Harness.CredentialFiles, tc.want)
		}
		if tc.want != nil && (len(cfg.Harness.CredentialSettings) != 1 || cfg.Harness.CredentialSettings[0].Fields["claudeAiOauth.accessToken"] != "secret") {
			t.Errorf("%s: credentialSettings = %+v, want the one setting", tc.name, cfg.Harness.CredentialSettings)
		}
	}
}
