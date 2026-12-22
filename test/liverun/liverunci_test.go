package liverun_test

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// liveRunCI runs scripts/live-run-ci.sh's run step with env added to the
// caller's environment, against a stand-in server that records its own
// environment. It returns the file the server writes that to, the script's
// output, and its error.
func liveRunCI(t *testing.T, env ...string) (serverEnv, out string, err error) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("CI runs the script on Linux, and it needs setsid")
	}
	root := t.TempDir()
	src, err := os.ReadFile("../../scripts/live-run-ci.sh")
	if err != nil {
		t.Fatal(err)
	}
	serverEnv = filepath.Join(root, "server.env")
	write(t, filepath.Join(root, "scripts/live-run-ci.sh"), string(src), 0o755)
	write(t, filepath.Join(root, "scripts/live-run.sh"), "#!/usr/bin/env bash\nexit 0\n", 0o755)
	// The script asks the CLI whether the server is up. The stand-in says so
	// only once the server has recorded its environment, since the script ends
	// the server as soon as the live run returns.
	write(t, filepath.Join(root, "build/discobox"), "#!/usr/bin/env bash\n[ -e '"+serverEnv+"' ]\n", 0o755)
	built := filepath.Join(root, "build/live-run/boxd")
	write(t, filepath.Join(built, "run-id"), "test\n", 0o644)
	for _, b := range []string{"pool", "agent", "platform", "claude-code"} {
		write(t, filepath.Join(built, b+".json"), `{"reference":"`+b+`"}`, 0o644)
	}
	write(t, filepath.Join(built, "bin/discobox-server"),
		"#!/usr/bin/env bash\nenv >'"+serverEnv+".partial'\nmv '"+serverEnv+".partial' '"+serverEnv+"'\nexec sleep 60\n", 0o755)

	cmd := exec.CommandContext(t.Context(), filepath.Join(root, "scripts/live-run-ci.sh"), "boxd", "run") //nolint:gosec // The test wrote this path itself.
	cmd.Env = append(os.Environ(), "BOXD_API_KEY="+key)
	cmd.Env = append(cmd.Env, env...)
	b, err := cmd.CombinedOutput()
	return serverEnv, string(b), err
}

// The Bash in nix develop, where CI runs the script, is built without
// compgen. BASH_ENV disables the builtin here to stand in for it.
func TestLiveRunCIServerInheritsNoServerConfigWithoutCompgen(t *testing.T) {
	noCompgen := filepath.Join(t.TempDir(), "no-compgen.sh")
	write(t, noCompgen, "enable -n compgen 2>/dev/null || true\n", 0o644)
	serverEnv, out, err := liveRunCI(t,
		"BASH_ENV="+noCompgen,
		"DISCOBOX_CALLER_SETTING=leak",
		"DATABASE_CALLER_SETTING=leak",
		"DISPATCHER_CALLER_SETTING=leak",
		"OTHER_CALLER_SETTING=kept",
	)
	if err != nil {
		t.Fatalf("live-run-ci.sh run: %v\n%s", err, out)
	}
	env, err := os.ReadFile(serverEnv)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(env), "\n") {
		if strings.HasSuffix(line, "_CALLER_SETTING=leak") {
			t.Errorf("the run's server inherited the caller's %s", line)
		}
	}
	if !strings.Contains(string(env), "OTHER_CALLER_SETTING=kept\n") {
		t.Error("the run's server lost a variable that is not server configuration")
	}
}

func TestLiveRunCIStopsWhenItCannotListTheCallersServerConfig(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "awk"), "#!/usr/bin/env bash\nexit 1\n", 0o755)
	serverEnv, out, err := liveRunCI(t, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("live-run-ci.sh run returned %v, want a failed exit:\n%s", err, out)
	}
	if !strings.Contains(out, "could not list the caller's server configuration") {
		t.Errorf("the output does not say why the script stopped:\n%s", out)
	}
	if _, err := os.Stat(serverEnv); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the server was started (stat %s: %v)", serverEnv, err)
	}
}
