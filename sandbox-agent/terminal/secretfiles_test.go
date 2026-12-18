package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	hc "github.com/discobox-ai/discobox/pkg/harnesscapture"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

//nolint:gosec // A path, not a credential.
const credentialsPath = ".claude/.credentials.json"

// credentialsTemplate is the shape harness/claude-code/configure.sh emits: the
// sentinel in accessToken, a placeholder refresh token, and a far-future expiry.
//
//nolint:gosec // A template and a placeholder, not credentials.
const credentialsTemplate = `{
  "claudeAiOauth": {
    "accessToken": {"$secret":"CLAUDE_CODE_OAUTH_TOKEN"},
    "refreshToken": "discobox-refresh-happens-in-the-control-plane",
    "expiresAt": 4102444800000,
    "scopes": ["user:inference"],
    "subscriptionType": "max"
  }
}`

func credentialsHarness() config.Harness {
	return config.Harness{
		ID: "harness_test",
		Files: []config.HarnessFile{
			{Path: credentialsPath, Content: credentialsTemplate},
		},
	}
}

func credentialsInstaller(home string) FileInstaller {
	return FileInstaller{
		HomeDirectory: home,
		Definition:    imageHarnessForCredentials(),
		Secrets: func() map[string]string {
			//nolint:gosec // A sentinel, which is non-secret by construction.
			return map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-sentinel"}
		},
	}
}

// What Claude Code writes on a 401: the same file, the credential fields
// emptied, everything else kept.
//
//nolint:gosec // Emptied fields, which is the whole point of the fixture.
const loggedOutCredentials = `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"scopes":["user:inference"],"subscriptionType":"max","subscriptionTypeSource":"oauth","rateLimitTier":"default_claude_ai"}}`

func TestRestoreSecretFilesRewritesClearedCredential(t *testing.T) {
	home := t.TempDir()
	installer := credentialsInstaller(home)
	harness := credentialsHarness()
	ctx := context.Background()

	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, credentialsPath)
	if err := os.WriteFile(path, []byte(loggedOutCredentials), 0o600); err != nil {
		t.Fatal(err)
	}

	restored, err := installer.RestoreSecretFiles(ctx, harness, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 || restored[0] != credentialsPath {
		t.Fatalf("restored = %v, want [%s]", restored, credentialsPath)
	}

	var got struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
			ExpiresAt   int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.OAuth.AccessToken != "sk-ant-oat01-sentinel" {
		t.Fatalf("accessToken = %q, want the sentinel back", got.OAuth.AccessToken)
	}
	if got.OAuth.ExpiresAt != 4102444800000 {
		t.Fatalf("expiresAt = %d, want the far-future expiry back", got.OAuth.ExpiresAt)
	}
}

func TestRestoreSecretFilesLeavesAnIntactFileAlone(t *testing.T) {
	home := t.TempDir()
	installer := credentialsInstaller(home)
	harness := credentialsHarness()
	ctx := context.Background()

	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, credentialsPath)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	restored, err := installer.RestoreSecretFiles(ctx, harness, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 0 {
		t.Fatalf("restored = %v, want nothing rewritten", restored)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("file was rewritten despite still carrying its sentinel")
	}
}

// A harness rewriting a file it owns keeps its own content, as long as the
// sentinel it was delivered is still in there.
func TestRestoreSecretFilesKeepsHarnessEditsAroundTheSentinel(t *testing.T) {
	home := t.TempDir()
	installer := credentialsInstaller(home)
	harness := credentialsHarness()
	ctx := context.Background()

	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, credentialsPath)
	edited := `{"claudeAiOauth":{"accessToken":"sk-ant-oat01-sentinel","subscriptionType":"pro"}}`
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := installer.RestoreSecretFiles(ctx, harness, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != edited {
		t.Fatalf("file = %s, want the harness's own edit preserved", raw)
	}
}

func TestRestoreSecretFilesIgnoresFilesWithoutASentinel(t *testing.T) {
	home := t.TempDir()
	installer := credentialsInstaller(home)
	harness := config.Harness{
		ID: "harness_test",
		Files: []config.HarnessFile{
			{Path: ".claude/settings.json", Content: `{"model":"opus"}`},
			// createOnly says the sandbox owns the file after the first write.
			{Path: ".claude/owned.json", CreateOnly: true, Content: `{"t":{"$secret":"CLAUDE_CODE_OAUTH_TOKEN"}}`},
		},
	}
	ctx := context.Background()

	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".claude/settings.json", ".claude/owned.json"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	restored, err := installer.RestoreSecretFiles(ctx, harness, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 0 {
		t.Fatalf("restored = %v, want nothing: one file carries no sentinel, the other is createOnly", restored)
	}
}

// A missing file is restored too: it is the same loss of the credential, and
// the harness reads the file's absence as being logged out either way.
func TestRestoreSecretFilesRecreatesADeletedFile(t *testing.T) {
	home := t.TempDir()
	installer := credentialsInstaller(home)
	harness := credentialsHarness()
	ctx := context.Background()

	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(home, credentialsPath)); err != nil {
		t.Fatal(err)
	}

	restored, err := installer.RestoreSecretFiles(ctx, harness, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 {
		t.Fatalf("restored = %v, want the deleted file back", restored)
	}
	if _, err := os.Stat(filepath.Join(home, credentialsPath)); err != nil {
		t.Fatal(err)
	}
}

// countingInstaller records how many times the reconciler asked it to work.
type countingInstaller struct{ calls atomic.Int32 }

func (c *countingInstaller) EnsureInstalled(context.Context, config.Harness, string, map[string]string) error {
	return nil
}

func (c *countingInstaller) RestoreSecretFiles(context.Context, config.Harness, map[string]string) ([]string, error) {
	c.calls.Add(1)
	return nil, nil
}

// Outside config mode it reconciles immediately rather than waiting a tick.
func TestWatchSecretFilesReconcilesOnStart(t *testing.T) {
	installer := &countingInstaller{}
	manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{WorkingRoot: t.TempDir(), RuntimeDir: t.TempDir(), Units: &fakeUnits{}})
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{execs: manager, harness: credentialsHarness(), installer: installer}
	ctx, cancel := context.WithCancel(context.Background())
	go svc.WatchSecretFiles(ctx, slog.New(slog.DiscardHandler))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && installer.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if n := installer.calls.Load(); n == 0 {
		t.Fatal("WatchSecretFiles did not reconcile on start")
	}
}

// Exercise the real exporter and capture protection before the restore, the
// interaction that previously left a running sandbox signed out forever.
func TestRestoreSecretFilesWithClaudeCapture(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required for built-in exporter")
	}
	root, err := filepath.Abs("../../harness")
	if err != nil {
		t.Fatal(err)
	}
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprint("local-login=", local), func(t *testing.T) {
			home := t.TempDir()
			installer := credentialsInstaller(home)
			harness := credentialsHarness()
			if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
				t.Fatal(err)
			}
			content := loggedOutCredentials
			if local {
				content = `{"claudeAiOauth":{"accessToken":"!unrecognized-login","refreshToken":"local-refresh"}}`
			}
			filename := filepath.Join(home, credentialsPath)
			if err := os.WriteFile(filename, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			//nolint:gosec // Runs the checked-in exporter with fixed fixture paths.
			cmd := exec.CommandContext(t.Context(), node, filepath.Join(root, "capture/runtime.cjs"), "claude-code", filepath.Join(root, "claude-code/image.json"), "export")
			cmd.Env = append(os.Environ(), "HOME="+home)
			cmd.Stdin = bytes.NewBufferString(`{"version":1,"baseline":{"files":[]},"sentinels":{}}`)
			data, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			var observed hc.Export
			if err := json.Unmarshal(data, &observed); err != nil {
				t.Fatal(err)
			}
			service, export, _ := captureFixture(t)
			*export = observed
			service.capture.home = home
			service.capture.secrets = installer.Secrets
			service.capture.state.Baseline.Files = nil
			service.capture.definition.Watch = []string{credentialsPath}
			service.capture.definition.CredentialFiles = []string{credentialsPath}
			installer.Capture = service.capture
			restored, err := installer.RestoreSecretFiles(t.Context(), harness, nil)
			if err != nil {
				t.Fatal(err)
			}
			data, err = os.ReadFile(filename)
			if err != nil {
				t.Fatal(err)
			}
			if local {
				if len(restored) != 0 || string(data) != content {
					t.Fatal("local login was overwritten")
				}
			} else if len(restored) != 1 || !bytes.Contains(data, []byte("sk-ant-oat01-sentinel")) {
				t.Fatal("signed-out credential was not restored")
			}
		})
	}
}

func imageHarnessForCredentials() *hc.Definition {
	return &hc.Definition{Providers: []hc.Provider{{ID: "anthropic", EnvName: "CLAUDE_CODE_OAUTH_TOKEN", Types: []string{"oauth"}}}, CredentialFiles: []string{credentialsPath}, CredentialSettings: []hc.Setting{{Path: credentialsPath, Fields: map[string]string{"claudeAiOauth.accessToken": "secret", "claudeAiOauth.refreshToken": "placeholder", "claudeAiOauth.expiresAt": "number", "claudeAiOauth.scopes": "string-array", "claudeAiOauth.subscriptionType": "string"}}}}
}

// piLike's credential document is one entry per provider.
func piLike() *hc.Definition {
	return &hc.Definition{
		Providers:          []hc.Provider{{ID: "anthropic", EnvName: "A", Types: []string{"token"}}, {ID: "xai", EnvName: "X", Types: []string{"token"}}},
		CredentialFiles:    []string{"auth.json"},
		CredentialSettings: []hc.Setting{{Path: "auth.json", Fields: map[string]string{"*.type": "string", "*.key": "secret"}}},
	}
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return doc
}

// The installer and the restore loop leave a signed-in provider's entry to
// the launcher and write the rest into the file there, keeping the person's
// own entries (ADR 26-12-15-359 §3).
func TestInstallLeavesASignedInEntryToTheLauncher(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	if err := os.WriteFile(path, []byte(`{"xai":{"type":"oauth","key":"the launcher's"},"mine":{"type":"api_key","key":"kept"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	installer := FileInstaller{
		HomeDirectory: home,
		Definition:    piLike(),
		Secrets:       func() map[string]string { return map[string]string{"A": "sentinel-a", "X": "sentinel-x"} },
		Metadata: func() map[string]sandboxconfig.SecretMetadata {
			return map[string]sandboxconfig.SecretMetadata{"X": {SignIn: &sandboxconfig.SecretSignIn{Provider: "xai", Type: "oauth"}}}
		},
	}
	harness := config.Harness{ID: "pi", Files: []config.HarnessFile{{Path: "auth.json", Content: `{"anthropic":{"type":"api_key","key":{"$secret":"A"}},"xai":{"type":"api_key","key":{"$secret":"X"}}}`}}}
	ctx := context.Background()
	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"anthropic": map[string]any{"type": "api_key", "key": "sentinel-a"},
		"xai":       map[string]any{"type": "oauth", "key": "the launcher's"},
		"mine":      map[string]any{"type": "api_key", "key": "kept"},
	}
	if got := readJSON(t, path); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
	if err := os.WriteFile(path, []byte(`{"xai":{"type":"oauth","key":"the launcher's"},"mine":{"type":"api_key","key":"kept"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	restored, err := installer.RestoreSecretFiles(ctx, harness, nil)
	if err != nil || len(restored) != 1 {
		t.Fatalf("restored = %v, %v", restored, err)
	}
	if got := readJSON(t, path); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("restored = %v, want %v", got, want)
	}
	// What the launcher reads names the sign-in, though the harness
	// captures nothing.
	context := readJSON(t, filepath.Join(home, ".config/discobox/harness-sentinels.json"))
	if fmt.Sprint(context["metadata"]) != "map[X:map[signIn:map[provider:xai type:oauth]]]" {
		t.Fatalf("context = %v", context)
	}
}

// A document whose every entry is withheld, or references a variable with
// no sentinel, is not installed, and fails nothing.
func TestADocumentWithNoLoginLeftIsNotInstalled(t *testing.T) {
	home := t.TempDir()
	installer := FileInstaller{HomeDirectory: home, Definition: piLike(), Secrets: func() map[string]string { return nil }}
	harness := config.Harness{ID: "pi", Files: []config.HarnessFile{{Path: "auth.json", Content: `{"anthropic":{"type":"api_key","key":{"$secret":"A"}}}`}}}
	if err := installer.EnsureInstalled(context.Background(), harness, "", nil); err != nil {
		t.Fatalf("install with an unbound reference = %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("a document with no login left was installed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config/discobox/harness-sentinels.json")); !os.IsNotExist(err) {
		t.Fatalf("a context with nothing to say was written: %v", err)
	}
}

// While a sign-in applies, a document with no entry for its provider is
// still written into the file there: the launcher's entry and the person's
// stay, at install and at restore.
func TestInstallKeepsTheLaunchersEntryForAProviderTheDocumentLacks(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	launcher := `{"xai":{"type":"oauth","key":"the launcher's"},"mine":{"type":"api_key","key":"kept"}}`
	if err := os.WriteFile(path, []byte(launcher), 0o600); err != nil {
		t.Fatal(err)
	}
	installer := FileInstaller{
		HomeDirectory: home,
		Definition:    piLike(),
		Secrets:       func() map[string]string { return map[string]string{"A": "sentinel-a", "X": "sentinel-x"} },
		Metadata: func() map[string]sandboxconfig.SecretMetadata {
			return map[string]sandboxconfig.SecretMetadata{"X": {SignIn: &sandboxconfig.SecretSignIn{Provider: "xai", Type: "oauth"}}}
		},
	}
	harness := config.Harness{ID: "pi", Files: []config.HarnessFile{{Path: "auth.json", Content: `{"anthropic":{"type":"api_key","key":{"$secret":"A"}}}`}}}
	ctx := context.Background()
	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"anthropic": map[string]any{"type": "api_key", "key": "sentinel-a"},
		"xai":       map[string]any{"type": "oauth", "key": "the launcher's"},
		"mine":      map[string]any{"type": "api_key", "key": "kept"},
	}
	if got := readJSON(t, path); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
	if err := os.WriteFile(path, []byte(launcher), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.RestoreSecretFiles(ctx, harness, nil); err != nil {
		t.Fatal(err)
	}
	if got := readJSON(t, path); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("restored = %v, want %v", got, want)
	}
}

// A harness with no files and no capture still tells its launcher of a
// sign-out, so the launcher removes what it wrote.
func TestASignOutReachesALauncherWithNothingInstalled(t *testing.T) {
	home := t.TempDir()
	signedIn := true
	installer := FileInstaller{
		HomeDirectory: home,
		Secrets:       func() map[string]string { return map[string]string{"X": "sentinel-x"} },
		Metadata: func() map[string]sandboxconfig.SecretMetadata {
			if !signedIn {
				return nil
			}
			return map[string]sandboxconfig.SecretMetadata{"X": {SignIn: &sandboxconfig.SecretSignIn{Provider: "xai", Type: "oauth"}}}
		},
	}
	harness := config.Harness{ID: "copilot"}
	ctx := context.Background()
	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	contextPath := filepath.Join(home, ".config/discobox/harness-sentinels.json")
	if got := readJSON(t, contextPath); got["metadata"] == nil {
		t.Fatalf("context = %v, want the sign-in", got)
	}
	signedIn = false
	if _, err := installer.RestoreSecretFiles(ctx, harness, nil); err != nil {
		t.Fatal(err)
	}
	if got := readJSON(t, contextPath); got["metadata"] != nil {
		t.Fatalf("context after sign-out = %v, want no sign-in", got)
	}
}
