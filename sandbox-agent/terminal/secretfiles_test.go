package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

//nolint:gosec // A path, not a credential.
const credentialsPath = ".claude/.credentials.json"

// credentialsTemplate is the shape of Claude Code's credentials document: the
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
		ID:          "harness_test",
		Declaration: claudeCredentials(),
		Files: []config.HarnessFile{
			{Path: credentialsPath, Content: credentialsTemplate},
		},
	}
}

func credentialsInstaller(home string) FileInstaller {
	return FileInstaller{
		HomeDirectory: home,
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

// A harness rewriting a file it owns keeps its own content, as long as what
// it was delivered is still in there.
func TestRestoreSecretFilesKeepsHarnessEditsAroundTheSentinel(t *testing.T) {
	home := t.TempDir()
	installer := credentialsInstaller(home)
	harness := credentialsHarness()
	ctx := context.Background()

	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, credentialsPath)
	edited := `{"mcpOAuth":{},"claudeAiOauth":{"accessToken":"sk-ant-oat01-sentinel","refreshToken":"discobox-refresh-happens-in-the-control-plane","expiresAt":4102444800000,"scopes":["user:inference"],"subscriptionType":"max","rateLimitTier":"default"}}`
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
	declaration := claudeCredentials()
	declaration.CredentialFiles = append(declaration.CredentialFiles, ".claude/owned.json")
	declaration.CredentialSettings = append(declaration.CredentialSettings, harnesscred.Setting{Path: ".claude/owned.json", Format: "json", Fields: map[string]string{"t": "secret"}})
	harness := config.Harness{
		ID:          "harness_test",
		Declaration: declaration,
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

// The install puts the delivered login back over one made in the box too, at a
// revive as at the first launch, and keeps the box's logins for providers
// nothing is delivered for.
func TestInstallPutsTheDeliveredLoginBackAndKeepsTheBoxsOthers(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	login := `{"anthropic":{"type":"oauth","access":"a-real-token","refresh":"a-real-refresh"},"openai":{"type":"api_key","key":"sk-the-boxs-own"}}`
	if err := os.WriteFile(path, []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
	installer := FileInstaller{HomeDirectory: home, Secrets: func() map[string]string { return map[string]string{"A": "sentinel-a"} }}
	harness := config.Harness{ID: "pi", Declaration: piLike(), Files: []config.HarnessFile{{Path: "auth.json", Content: `{"anthropic":{"type":"api_key","key":{"$secret":"A"}}}`}}}
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	got := readJSON(t, path)
	want := map[string]any{
		"anthropic": map[string]any{"type": "api_key", "key": "sentinel-a"},
		"openai":    map[string]any{"type": "api_key", "key": "sk-the-boxs-own"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("file = %v, want %v", got, want)
	}
	// Windows files have no Unix mode to check.
	if runtime.GOOS == "windows" {
		return
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v; want the box's 0600 kept", info.Mode(), err)
	}
}

// Every value Discobox writes counts, not the token alone: the account a
// sentinel stands for can change under it.
func TestRestoreSecretFilesRestoresEveryDeliveredValue(t *testing.T) {
	home := t.TempDir()
	installer := credentialsInstaller(home)
	harness := credentialsHarness()
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, credentialsPath)
	want := readJSON(t, path)
	got := readJSON(t, path)
	oauth := got["claudeAiOauth"].(map[string]any)
	oauth["subscriptionType"] = "somebody-elses"
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	restored, err := installer.RestoreSecretFiles(t.Context(), harness, nil)
	if err != nil || len(restored) != 1 {
		t.Fatalf("restored = %v, %v; want the file", restored, err)
	}
	if got := readJSON(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("file = %v, want %v", got, want)
	}
}

// codexLike is Codex's auth.json: one document holding either kind of login,
// with the fields Codex would use instead of the delivered one.
func codexLike() harnesscred.Declaration {
	return harnesscred.Declaration{CredentialFiles: []string{"auth.json"}, CredentialSettings: []harnesscred.Setting{{
		Path: "auth.json", Format: "json",
		Fields: map[string]string{
			"OPENAI_API_KEY": "secret-or-null", "tokens.access_token": "secret",
			"tokens.refresh_token": "placeholder", "last_refresh": "string",
		},
		Competing: []string{"auth_mode", "tokens", "OPENAI_API_KEY"},
	}}}
}

// A login made with an API key over a delivered ChatGPT one leaves fields the
// CLI would use instead, and they go with it; the values the document sets
// besides the login come back.
func TestRestoreSecretFilesRemovesWhatTheCLIWouldUseInstead(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	installer := FileInstaller{HomeDirectory: home, Secrets: func() map[string]string { return map[string]string{"A": "sentinel-a"} }}
	harness := config.Harness{ID: "codex", Declaration: codexLike(), Files: []config.HarnessFile{{Path: "auth.json", Content: `{"OPENAI_API_KEY":null,"tokens":{"access_token":{"$secret":"A"},"refresh_token":"placeholder"},"last_refresh":"2099-01-01T00:00:00Z"}`}}}
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	want := readJSON(t, path)
	if err := os.WriteFile(path, []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-real","last_refresh":"2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.RestoreSecretFiles(t.Context(), harness, nil); err != nil {
		t.Fatal(err)
	}
	if got := readJSON(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("file = %v, want %v", got, want)
	}
}

// A login no longer delivered goes with the sentinel it was written with, and
// the file with it when nothing else is in it. One the box made stays.
func TestRestoreSecretFilesRemovesALoginNoLongerDelivered(t *testing.T) {
	for name, tc := range map[string]struct{ add, want string }{
		"nothing else":        {},
		"the box's own entry": {add: `"openai":{"type":"api_key","key":"sk-the-boxs-own"}`, want: `{"openai":{"type":"api_key","key":"sk-the-boxs-own"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, "auth.json")
			sentinels := map[string]string{"A": "sentinel-a"}
			installer := FileInstaller{HomeDirectory: home, Secrets: func() map[string]string { return sentinels },
				History: LoadSentinelHistory(filepath.Join(t.TempDir(), "history.json"))}
			harness := config.Harness{ID: "pi", Declaration: piLike(), Files: []config.HarnessFile{{Path: "auth.json", Content: `{"anthropic":{"type":"api_key","key":{"$secret":"A"}}}`}}}
			if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
				t.Fatal(err)
			}
			if tc.add != "" {
				if err := os.WriteFile(path, []byte(`{"anthropic":{"type":"api_key","key":"sentinel-a"},`+tc.add+`}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			sentinels = map[string]string{}
			if _, err := installer.RestoreSecretFiles(t.Context(), harness, nil); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if tc.want == "" {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("file = %s, %v; want it gone", raw, err)
				}
				return
			}
			var got, want any
			if err != nil || json.Unmarshal(raw, &got) != nil || json.Unmarshal([]byte(tc.want), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("file = %s, %v; want %s", raw, err, tc.want)
			}
		})
	}
}

// What the CLI derives from a delivered login and stores itself is not a
// difference.
func TestRestoreSecretFilesLeavesDerivedValues(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	declaration := piLike()
	declaration.CredentialSettings[0].Derived = []string{"*.access", "*.expires"}
	declaration.CredentialSettings[0].Fields = map[string]string{"*.type": "string", "*.refresh": "secret", "*.access": "secret-or-placeholder", "*.expires": "number"}
	installer := FileInstaller{HomeDirectory: home, Secrets: func() map[string]string { return map[string]string{"A": "sentinel-a"} }}
	harness := config.Harness{ID: "pi", Declaration: declaration, Files: []config.HarnessFile{{Path: "auth.json", Content: `{"github-copilot":{"type":"oauth","refresh":{"$secret":"A"},"access":"placeholder","expires":1}}`}}}
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	exchanged := `{"github-copilot":{"type":"oauth","refresh":"sentinel-a","access":"exchanged","expires":99}}`
	if err := os.WriteFile(path, []byte(exchanged), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, again := range []func() error{
		func() error {
			_, err := installer.RestoreSecretFiles(t.Context(), harness, nil)
			return err
		},
		func() error { return installer.EnsureInstalled(t.Context(), harness, "", nil) },
	} {
		if err := again(); err != nil {
			t.Fatal(err)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != exchanged {
			t.Fatalf("file = %s, %v; want the derived values kept", raw, err)
		}
	}
}

// A link out of the home is not followed: the agent reads as root and writes
// what it read back as the box's user.
func TestRestoreSecretFilesFollowsNoLinkOutOfTheHome(t *testing.T) {
	home, outside := t.TempDir(), filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(outside, []byte(`{"token":"root-only"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, credentialsPath)); err != nil {
		t.Fatal(err)
	}
	restored, err := credentialsInstaller(home).RestoreSecretFiles(t.Context(), credentialsHarness(), nil)
	if err == nil || len(restored) != 0 {
		t.Fatalf("restored = %v, %v; want it refused", restored, err)
	}
	if info, err := os.Lstat(filepath.Join(home, credentialsPath)); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v", err)
	}
}

// An install waits for a launcher that holds the credential lock.
func TestInstallWaitsForTheCredentialLock(t *testing.T) {
	home := t.TempDir()
	release, err := lockCredentials(t.Context(), home, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- credentialsInstaller(home).EnsureInstalled(context.Background(), credentialsHarness(), "", nil)
	}()
	select {
	case err := <-done:
		t.Fatalf("install finished while the lock was held: %v", err)
	case <-time.After(3 * lockRetry):
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The restore command runs as part of a pass, in the box's home, once there
// is a context for it to compare with.
func TestRestoreSecretFilesRunsTheBundlesRestoreCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell")
	}
	home := t.TempDir()
	harness := credentialsHarness()
	harness.CredentialRestoreCommand = []string{"/bin/sh", "-c", `printf x >> "$HOME/ran"`}
	nothing := FileInstaller{HomeDirectory: home}
	if _, err := nothing.RestoreSecretFiles(t.Context(), harness, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "ran")); err == nil {
		t.Fatal("ran with nothing ever delivered")
	}
	if _, err := credentialsInstaller(home).RestoreSecretFiles(t.Context(), harness, nil); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(home, "ran")); err != nil || string(raw) != "x" {
		t.Fatalf("ran = %q, %v; want once", raw, err)
	}
}

// An entry that still holds a sentinel the box was delivered earlier is
// repaired to the current one: a binding reminted, and the harness kept the
// old file.
func TestRestoreSecretFilesRepairsAnEarlierSentinel(t *testing.T) {
	home := t.TempDir()
	current := "sk-ant-oat01-earlier"
	installer := credentialsInstaller(home)
	installer.History = LoadSentinelHistory(filepath.Join(t.TempDir(), "history.json"))
	installer.Secrets = func() map[string]string { return map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": current} }
	harness := credentialsHarness()
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	current = "sk-ant-oat01-current"
	restored, err := installer.RestoreSecretFiles(t.Context(), harness, nil)
	if err != nil || len(restored) != 1 {
		t.Fatalf("restored = %v, %v; want the file", restored, err)
	}
	got := readJSON(t, filepath.Join(home, credentialsPath))
	if token := got["claudeAiOauth"].(map[string]any)["accessToken"]; token != current {
		t.Fatalf("accessToken = %v, want the current sentinel", token)
	}
}

// Each entry is repaired alone: the other entries of the file, and the
// fields around them, stay.
func TestRestoreSecretFilesRepairsOneEntry(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	installer := FileInstaller{
		HomeDirectory: home,
		Secrets:       func() map[string]string { return map[string]string{"A": "sentinel-a", "X": "sentinel-x"} },
	}
	harness := config.Harness{ID: "pi", Declaration: piLike(), Files: []config.HarnessFile{{Path: "auth.json", Content: `{"anthropic":{"type":"api_key","key":{"$secret":"A"}},"xai":{"type":"api_key","key":{"$secret":"X"}}}`}}}
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"anthropic":{"type":"api_key","key":""},"xai":{"type":"api_key","key":"sentinel-x","note":"the harness's"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if restored, err := installer.RestoreSecretFiles(t.Context(), harness, nil); err != nil || len(restored) != 1 {
		t.Fatalf("restored = %v, %v", restored, err)
	}
	want := map[string]any{
		"anthropic": map[string]any{"type": "api_key", "key": "sentinel-a"},
		"xai":       map[string]any{"type": "api_key", "key": "sentinel-x", "note": "the harness's"},
	}
	if got := readJSON(t, path); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("restored = %v, want %v", got, want)
	}
}

// A list's entries are repaired where the install put them, and one missing
// from the list is added.
func TestRestoreSecretFilesRepairsAListsEntries(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "omp.json")
	declaration := harnesscred.Declaration{
		CredentialFiles:    []string{"omp.json"},
		CredentialSettings: []harnesscred.Setting{{Path: "omp.json", Format: "json", Fields: map[string]string{"version": "number", "credentials.*.provider": "string", "credentials.*.credential.key": "secret"}}},
	}
	installer := FileInstaller{HomeDirectory: home, Secrets: func() map[string]string { return map[string]string{"A": "sentinel-a", "B": "sentinel-b"} }}
	harness := config.Harness{ID: "omp", Declaration: declaration, Files: []config.HarnessFile{{Path: "omp.json", Content: `{"version":1,"credentials":[` +
		`{"provider":"a","credential":{"key":{"$secret":"A"}}},{"provider":"b","credential":{"key":{"$secret":"B"}}}]}`}}}
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"credentials":[{"provider":"a","credential":{"key":null}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if restored, err := installer.RestoreSecretFiles(t.Context(), harness, nil); err != nil || len(restored) != 1 {
		t.Fatalf("restored = %v, %v", restored, err)
	}
	want := `map[credentials:[map[credential:map[key:sentinel-a] provider:a] map[credential:map[key:sentinel-b] provider:b]] version:1]`
	if got := fmt.Sprint(readJSON(t, path)); got != want {
		t.Fatalf("restored = %s, want %s", got, want)
	}
}

// A document delivered with no sentinel in it is never restored.
func TestRestoreSecretFilesIgnoresADocumentWithNoSentinel(t *testing.T) {
	home := t.TempDir()
	installer := credentialsInstaller(home)
	declaration := harnesscred.Declaration{CredentialFiles: []string{".copilot/config.json"}}
	harness := config.Harness{ID: "copilot", Declaration: declaration, Files: []config.HarnessFile{{Path: ".copilot/config.json", Content: `{"trusted_folders":["/workspace"]}`}}}
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(home, ".copilot/config.json")); err != nil {
		t.Fatal(err)
	}
	if restored, err := installer.RestoreSecretFiles(t.Context(), harness, nil); err != nil || len(restored) != 0 {
		t.Fatalf("restored = %v, %v; want nothing", restored, err)
	}
}

// The history outlives the agent: a new one reads what the last delivered,
// within its bounds, and a harness's launchers are told of it, one with no
// credential document too.
func TestSentinelHistoryIsKeptAndPublished(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	history := LoadSentinelHistory(path)
	for n := range maxSentinelsPerVariable + 1 {
		if _, err := history.Record(map[string]string{"A": fmt.Sprint("sentinel-", n)}); err != nil {
			t.Fatal(err)
		}
	}
	again := LoadSentinelHistory(path)
	if again.DeliveredAny("sentinel-0") || !again.DeliveredAny("sentinel-1") || !again.DeliveredAny(fmt.Sprint("sentinel-", maxSentinelsPerVariable)) {
		t.Fatal("the history did not keep the newest sentinels across a restart")
	}
	// Windows files have no Unix mode to check.
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("history file = %v, %v; want the agent's alone", info, err)
		}
	}
	home := t.TempDir()
	installer := FileInstaller{HomeDirectory: home, History: again, Secrets: func() map[string]string { return map[string]string{"A": "sentinel-new"} }}
	if err := installer.EnsureInstalled(t.Context(), config.Harness{ID: "shell"}, "", nil); err != nil {
		t.Fatal(err)
	}
	published := readJSON(t, filepath.Join(home, sentinelContextPath))
	known := published["knownSentinels"].(map[string]any)["A"].([]any)
	if len(known) != maxSentinelsPerVariable || known[len(known)-1] != "sentinel-new" || published["sentinels"].(map[string]any)["A"] != "sentinel-new" {
		t.Fatalf("published = %v", published)
	}
}

// An older agent's capture state is removed, and the directories stay.
func TestRemoveCaptureState(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCaptureState(dir, filepath.Join(dir, "missing")); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("left %v, %v", entries, err)
	}
}

func claudeCredentials() harnesscred.Declaration {
	return harnesscred.Declaration{CredentialFiles: []string{credentialsPath}, CredentialSettings: []harnesscred.Setting{{Path: credentialsPath, Format: "json", Fields: map[string]string{"claudeAiOauth.accessToken": "secret", "claudeAiOauth.refreshToken": "placeholder", "claudeAiOauth.expiresAt": "number", "claudeAiOauth.scopes": "string-array", "claudeAiOauth.subscriptionType": "string"}}}}
}

// piLike's credential document is one entry per provider.
func piLike() harnesscred.Declaration {
	return harnesscred.Declaration{
		CredentialFiles:    []string{"auth.json"},
		CredentialSettings: []harnesscred.Setting{{Path: "auth.json", Format: "json", Fields: map[string]string{"*.type": "string", "*.key": "secret"}}},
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
// the launcher and write the rest into the file there, keeping its other
// fields (ADR 26-12-15-359 §3).
func TestInstallLeavesASignedInEntryToTheLauncher(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	if err := os.WriteFile(path, []byte(`{"xai":{"type":"oauth","key":"sentinel-x"},"note":"kept"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	installer := FileInstaller{
		HomeDirectory: home,
		Secrets:       func() map[string]string { return map[string]string{"A": "sentinel-a", "X": "sentinel-x"} },
		Metadata: func() map[string]sandboxconfig.SecretMetadata {
			return map[string]sandboxconfig.SecretMetadata{"X": {SignIn: &sandboxconfig.SecretSignIn{Provider: "xai", Type: "oauth"}}}
		},
	}
	harness := config.Harness{ID: "pi", Declaration: piLike(), Files: []config.HarnessFile{{Path: "auth.json", Content: `{"anthropic":{"type":"api_key","key":{"$secret":"A"}},"xai":{"type":"api_key","key":{"$secret":"X"}}}`}}}
	ctx := context.Background()
	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"anthropic": map[string]any{"type": "api_key", "key": "sentinel-a"},
		"xai":       map[string]any{"type": "oauth", "key": "sentinel-x"},
		"note":      "kept",
	}
	if got := readJSON(t, path); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
	if err := os.WriteFile(path, []byte(`{"xai":{"type":"oauth","key":"sentinel-x"},"note":"kept"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	restored, err := installer.RestoreSecretFiles(ctx, harness, nil)
	if err != nil || len(restored) != 1 {
		t.Fatalf("restored = %v, %v", restored, err)
	}
	if got := readJSON(t, path); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("restored = %v, want %v", got, want)
	}
	// What the launcher reads names the sign-in.
	context := readJSON(t, filepath.Join(home, ".config/discobox/harness-sentinels.json"))
	if fmt.Sprint(context["metadata"]) != "map[X:map[signIn:map[provider:xai type:oauth]]]" {
		t.Fatalf("context = %v", context)
	}
}

// A document whose every entry is withheld, or references a variable with
// no sentinel, is not installed, and fails nothing.
func TestADocumentWithNoLoginLeftIsNotInstalled(t *testing.T) {
	home := t.TempDir()
	installer := FileInstaller{HomeDirectory: home, Secrets: func() map[string]string { return nil }}
	harness := config.Harness{ID: "pi", Declaration: piLike(), Files: []config.HarnessFile{{Path: "auth.json", Content: `{"anthropic":{"type":"api_key","key":{"$secret":"A"}}}`}}}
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
// still written into the file there: the launcher's entry and the file's
// other fields stay, at install and at restore.
func TestInstallKeepsTheLaunchersEntryForAProviderTheDocumentLacks(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	launcher := `{"xai":{"type":"oauth","key":"sentinel-x"},"note":"kept"}`
	if err := os.WriteFile(path, []byte(launcher), 0o600); err != nil {
		t.Fatal(err)
	}
	installer := FileInstaller{
		HomeDirectory: home,
		Secrets:       func() map[string]string { return map[string]string{"A": "sentinel-a", "X": "sentinel-x"} },
		Metadata: func() map[string]sandboxconfig.SecretMetadata {
			return map[string]sandboxconfig.SecretMetadata{"X": {SignIn: &sandboxconfig.SecretSignIn{Provider: "xai", Type: "oauth"}}}
		},
	}
	harness := config.Harness{ID: "pi", Declaration: piLike(), Files: []config.HarnessFile{{Path: "auth.json", Content: `{"anthropic":{"type":"api_key","key":{"$secret":"A"}}}`}}}
	ctx := context.Background()
	if err := installer.EnsureInstalled(ctx, harness, "", nil); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"anthropic": map[string]any{"type": "api_key", "key": "sentinel-a"},
		"xai":       map[string]any{"type": "oauth", "key": "sentinel-x"},
		"note":      "kept",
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

// A harness with no files still tells its launcher of a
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

// A credential document whose schema names no fields, as Copilot's
// config.json, can hold no reference the box could tell its own sentinels
// by. So one already in the home is the box's own: a /login made there is
// never rewritten by a new terminal's install, and the delivered file is
// written only where there is none (ADR 26-12-18-506 §8).
func TestInstallKeepsADocumentWhoseSchemaNamesNoFields(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".copilot", "config.json")
	declaration := harnesscred.Declaration{CredentialFiles: []string{".copilot/config.json"}}
	harness := config.Harness{ID: "copilot", Declaration: declaration, Files: []config.HarnessFile{{Path: ".copilot/config.json", Content: `{"banner":"never"}`}}}
	installer := FileInstaller{HomeDirectory: home}

	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := readJSON(t, path); len(got) != 1 || got["banner"] != "never" {
		t.Fatalf("file = %v; want the delivered one where there was none", got)
	}
	login := `{"banner":"never","copilot_tokens":{"https://github.com:me":"gho_made_in_the_box"},"logged_in_users":[{"host":"https://github.com","login":"me"}]}`
	if err := os.WriteFile(path, []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != login {
		t.Fatalf("file = %s, %v; want the box's login", raw, err)
	}
	// A changed delivery, such as an edited override, is not written over it.
	harness.Files[0].Content = `{"banner":"always"}`
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != login {
		t.Fatalf("file = %s, %v; want the box's login after a changed delivery", raw, err)
	}
}

// shippedDeclaration is the credential declaration the built-in harness id
// ships in its image.json.
func shippedDeclaration(t *testing.T, id string) harnesscred.Declaration {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "harness", id, "image.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Harness harnesscred.Declaration `json:"harness"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Harness.CredentialFiles) != 1 {
		t.Fatalf("%s declares credential files %v, want one", id, manifest.Harness.CredentialFiles)
	}
	// The command is the image's own, installed nowhere a test runs.
	manifest.Harness.CredentialRestoreCommand = nil
	return manifest.Harness
}

// A restore leaves a document holding what was delivered untouched, and puts
// it back over a {"$secret": NAME} reference an agent that read no declaration
// wrote literally, and over a login made in the box. Each case uses a
// harness's shipped credentialSettings.
func TestRestoreUsesTheShippedSchemas(t *testing.T) {
	const sentinel = "sentinel-anthropic"
	const refresh = "discobox-refresh-happens-in-the-control-plane"
	ref := `{"$secret":"ANTHROPIC_OAUTH"}`
	for _, tc := range []struct {
		id    string
		shape func(access, refresh string) string
	}{
		{"pi", func(a, r string) string {
			return `{"anthropic":{"type":"oauth","access":` + a + `,"refresh":` + r + `,"expires":1}}`
		}},
		{"omp", func(a, r string) string {
			return `{"version":1,"credentials":{"anthropic":{"provider":"anthropic","credential":{"type":"oauth","access":` + a + `,"refresh":` + r + `}}}}`
		}},
		{"opencode", func(a, r string) string {
			return `{"anthropic":{"id":"anthropic","value":{"type":"oauth","access":` + a + `,"refresh":` + r + `}}}`
		}},
	} {
		declaration := shippedDeclaration(t, tc.id)
		path := declaration.CredentialFiles[0]
		quote := strconv.Quote
		file := config.HarnessFile{Path: path, Content: tc.shape(ref, quote(refresh))}
		for _, c := range []struct {
			name, onDisk string
			differs      bool
		}{
			{"the sentinel and the placeholder", tc.shape(quote(sentinel), quote(refresh)), false},
			{"the reference written literally", tc.shape(ref, quote(refresh)), true},
			{"a login made in the box", tc.shape(quote("sk-ant-oat01-real"), quote("sk-ant-ort01-real")), true},
		} {
			home := t.TempDir()
			full := filepath.Join(home, path)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(c.onDisk), 0o600); err != nil {
				t.Fatal(err)
			}
			installer := FileInstaller{HomeDirectory: home, Secrets: func() map[string]string { return map[string]string{"ANTHROPIC_OAUTH": sentinel} }}
			harness := config.Harness{ID: tc.id, Declaration: declaration, Files: []config.HarnessFile{file}}
			restored, err := installer.RestoreSecretFiles(t.Context(), harness, nil)
			if err != nil {
				t.Fatalf("%s, %s: %v", tc.id, c.name, err)
			}
			if differs := len(restored) == 1; differs != c.differs {
				t.Errorf("%s, %s: restored = %v, want a restore %t", tc.id, c.name, restored, c.differs)
			}
		}
	}
}
