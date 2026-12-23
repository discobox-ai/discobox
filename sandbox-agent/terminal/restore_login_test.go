package terminal

import (
	"os"
	"path/filepath"
	"testing"
)

// The delivered sentinel goes back over a login made in the box, so no raw
// token stays on disk and the box keeps following its config.
func TestRestoreSecretFilesRestoresOverALoginMadeInTheBox(t *testing.T) {
	home := t.TempDir()
	installer := credentialsInstaller(home)
	harness := credentialsHarness()
	if err := installer.EnsureInstalled(t.Context(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, credentialsPath)
	login := `{"claudeAiOauth":{"accessToken":"sk-ant-oat01-a-real-login","refreshToken":"local-refresh"}}`
	if err := os.WriteFile(path, []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.RestoreSecretFiles(t.Context(), harness, nil); err != nil {
		t.Fatal(err)
	}
	oauth := readJSON(t, path)["claudeAiOauth"].(map[string]any)
	if got := oauth["accessToken"]; got != "sk-ant-oat01-sentinel" {
		t.Errorf("accessToken = %q, want the delivered sentinel", got)
	}
	if got := oauth["refreshToken"]; got != "discobox-refresh-happens-in-the-control-plane" {
		t.Errorf("refreshToken = %q, want the delivered placeholder", got)
	}
}
