// Package ubuntuapt_test checks apt-get-retry, the retrying apt-get the shared
// Ubuntu apt setup (scripts/ubuntu-apt) installs in every image on the Ubuntu
// pin, run with apt-get and apt-helper stubbed.
package ubuntuapt_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const aptMirrorList = "http://first/ubuntu\tpriority:1\nhttp://down/ubuntu\tpriority:2\nhttp://third/ubuntu\tpriority:3\n"

// aptGetRetryScript returns apt-get-retry as every stage on the Ubuntu pin
// installs it: the one file the shared apt setup (scripts/ubuntu-apt/setup)
// copies into /usr/local/sbin.
func aptGetRetryScript(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ubuntu-apt", "apt-get-retry"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// aptRetryRun runs apt-get-retry with apt-get and
// apt-helper stubbed. apt-get's attempts exit with statuses in turn (the last
// one repeating), "sleep" standing for an attempt that stalls; apt-helper
// serves every mirror but http://down, or none with APT_STUB_ALL_DOWN set in
// the test's environment. Each step is one apt-get-retry call, as a
// Dockerfile RUN chains `apt-get-retry update && apt-get-retry install`, run
// in turn until one fails: one mirror list, one record of failed mirrors, and
// one apt-get stub counting its calls across them. It returns apt-get's calls,
// each its arguments and the mirror list it saw, and the script's stderr.
func aptRetryRun(t *testing.T, statuses []string, steps ...[]string) (calls []string, stderr string, err error) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("apt-get-retry runs in the Linux image build, with coreutils' timeout")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(dir, "ubuntu.list")
	if err := os.WriteFile(list, []byte(aptMirrorList), 0o644); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "statuses"), []byte(strings.Join(statuses, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	aptGet := `#!/bin/sh
dir=` + dir + `
{ echo "$*"; tr '\t' ' ' <` + list + ` | cut -d' ' -f1 | paste -sd' '; } >>"$dir/calls"
n=$(($(cat "$dir/n" 2>/dev/null || echo 0) + 1)); echo "$n" >"$dir/n"
status=$(sed -n "${n}p" "$dir/statuses"); [ -n "$status" ] || status=$(tail -n1 "$dir/statuses")
if [ "$status" = sleep ]; then exec sleep 30; fi
exit "$status"
`
	helper := `#!/bin/sh
[ -z "${APT_STUB_ALL_DOWN-}" ] || exit 100
for a; do case "$a" in http://down/*) exit 100 ;; esac; done
`
	for name, body := range map[string]string{"apt-get": aptGet, "apt-helper": helper} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(dir, "apt-get-retry")
	if err := os.WriteFile(script, []byte(aptGetRetryScript(t)), 0o755); err != nil {
		t.Fatal(err)
	}
	failed := filepath.Join(dir, "failed")
	var out strings.Builder
	for _, args := range steps {
		cmd := exec.CommandContext(t.Context(), script, args...)
		cmd.Env = append(os.Environ(),
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"APT_RETRY_LIST="+list,
			"APT_RETRY_HELPER="+filepath.Join(bin, "apt-helper"),
			"APT_RETRY_WAIT=0",
			"APT_RETRY_LIMIT=2",
			"APT_RETRY_FAILED="+failed,
		)
		cmd.Stderr = &out
		if err = cmd.Run(); err != nil {
			break
		}
	}
	if got, readErr := os.ReadFile(list); readErr != nil || string(got) != aptMirrorList {
		t.Fatalf("mirror list after the run = %q, %v; want it as it was", got, readErr)
	}
	raw, readErr := os.ReadFile(log)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	for i := 0; i+1 < len(lines); i += 2 {
		calls = append(calls, lines[i]+" | "+lines[i+1])
	}
	return calls, out.String(), err
}

// A mirror mid-sync fails an update; the next attempt starts on another
// mirror, so InRelease and its indexes come from one host, and succeeds. A
// mirror that does not answer is left out, for the attempt only.
func TestAptGetRetryRepeatsAFailedUpdateLeavingADownMirrorOut(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"100", "0"}, []string{"update"})
	if err != nil {
		t.Fatalf("apt-get-retry update: %v\n%s", err, stderr)
	}
	want := []string{
		"update --error-on=any | http://first/ubuntu http://third/ubuntu",
		"update --error-on=any | http://third/ubuntu http://first/ubuntu",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("apt-get calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
	for _, line := range []string{
		"http://down/ubuntu did not serve",
		"attempt 1 leaves it out",
		"apt-get update failed with status 100, attempt 1 of 3",
	} {
		if !strings.Contains(stderr, line) {
			t.Errorf("stderr lacks %q:\n%s", line, stderr)
		}
	}
}

// An update that keeps failing fails the step after the last attempt, with
// apt-get's status.
func TestAptGetRetryGivesUpAfterItsAttempts(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"100"}, []string{"update"})
	var exit *exec.ExitError
	if err == nil || !errors.As(err, &exit) || exit.ExitCode() != 100 {
		t.Fatalf("apt-get-retry update = %v, want exit status 100\n%s", err, stderr)
	}
	if len(calls) != 3 {
		t.Fatalf("apt-get ran %d times, want 3:\n%s", len(calls), strings.Join(calls, "\n"))
	}
}

// An install retries only its download, a stalled attempt cut off at the
// limit and retried against the indexes it had (a slow mirror is no reason to
// read another's), and then installs once from what was downloaded, with the
// mirror list as the image keeps it.
func TestAptGetRetryRetriesAnInstallsDownloadAndInstallsOnce(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"sleep", "0", "0"}, []string{"install", "-y", "jq"})
	if err != nil {
		t.Fatalf("apt-get-retry install: %v\n%s", err, stderr)
	}
	want := []string{
		"install --download-only -y jq | http://first/ubuntu http://third/ubuntu",
		"install --download-only -y jq | http://third/ubuntu http://first/ubuntu",
		"install -y jq | http://first/ubuntu http://down/ubuntu http://third/ubuntu",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("apt-get calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(stderr, "apt-get install took over 2s, attempt 1 of 3") {
		t.Errorf("stderr does not name the stalled attempt:\n%s", stderr)
	}
}

// A mirror staler than the one an earlier step installed from serves indexes
// the install cannot resolve (dbus-x11 needing an older dbus than the one
// installed), so an install's retry reads the indexes again, from the mirrors
// its attempt reads, before it downloads; an update that fails there fails the
// attempt, and says so.
func TestAptGetRetryReadsTheIndexesAgainBeforeRetryingAnInstall(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"100", "100", "0", "0", "0"}, []string{"install", "-y", "dbus-x11"})
	if err != nil {
		t.Fatalf("apt-get-retry install: %v\n%s", err, stderr)
	}
	want := []string{
		"install --download-only -y dbus-x11 | http://first/ubuntu http://third/ubuntu",
		"update --error-on=any | http://third/ubuntu http://first/ubuntu",
		"update --error-on=any | http://first/ubuntu http://third/ubuntu",
		"install --download-only -y dbus-x11 | http://first/ubuntu http://third/ubuntu",
		"install -y dbus-x11 | http://first/ubuntu http://down/ubuntu http://third/ubuntu",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("apt-get calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
	for _, line := range []string{
		"apt-get install failed with status 100, attempt 1 of 3",
		"apt-get update failed with status 100, attempt 2 of 3",
	} {
		if !strings.Contains(stderr, line) {
			t.Errorf("stderr lacks %q:\n%s", line, stderr)
		}
	}
}

// Once an install has read the indexes again, a download that then times out
// keeps them: the next attempt retries the download alone.
func TestAptGetRetryKeepsReadIndexesWhenADownloadTimesOut(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"100", "0", "sleep", "0", "0"}, []string{"install", "-y", "dbus-x11"})
	if err != nil {
		t.Fatalf("apt-get-retry install: %v\n%s", err, stderr)
	}
	want := []string{
		"install --download-only -y dbus-x11 | http://first/ubuntu http://third/ubuntu",
		"update --error-on=any | http://third/ubuntu http://first/ubuntu",
		"install --download-only -y dbus-x11 | http://third/ubuntu http://first/ubuntu",
		"install --download-only -y dbus-x11 | http://first/ubuntu http://third/ubuntu",
		"install -y dbus-x11 | http://first/ubuntu http://down/ubuntu http://third/ubuntu",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("apt-get calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(stderr, "apt-get install took over 2s, attempt 2 of 3") {
		t.Errorf("stderr does not name the stalled attempt:\n%s", stderr)
	}
}

// With no mirror answering, an attempt reads them all, rather than none, and
// says so.
func TestAptGetRetryReadsEveryMirrorWhenNoneAnswers(t *testing.T) {
	t.Setenv("APT_STUB_ALL_DOWN", "1")
	calls, stderr, err := aptRetryRun(t, []string{"0"}, []string{"update"})
	if err != nil {
		t.Fatalf("apt-get-retry update: %v\n%s", err, stderr)
	}
	if want := "update --error-on=any | http://first/ubuntu http://down/ubuntu http://third/ubuntu"; len(calls) != 1 || calls[0] != want {
		t.Fatalf("apt-get calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), want)
	}
	if !strings.Contains(stderr, "no mirror served") || !strings.Contains(stderr, "attempt 1 reads them all") || strings.Contains(stderr, "leaves it out") {
		t.Errorf("stderr does not say the attempt reads every mirror:\n%s", stderr)
	}
}

// A mirror that serves InRelease within 5s but trickles everything else stalls
// an update past its limit, and the retry moves on to another mirror. The
// install that follows in the same stage must not go back to it: ux-smoke's
// base image spent 150s on the stalled update and then downloaded its packages
// from that same mirror at about 20 seconds a package.
func TestAptGetRetryInstallDoesNotReturnToTheMirrorAnUpdateStalledOn(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"sleep", "0", "0", "0"},
		[]string{"update"}, []string{"install", "-y", "jq"})
	if err != nil {
		t.Fatalf("apt-get-retry update && install: %v\n%s", err, stderr)
	}
	want := []string{
		"update --error-on=any | http://first/ubuntu http://third/ubuntu",
		"update --error-on=any | http://third/ubuntu http://first/ubuntu",
		"install --download-only -y jq | http://third/ubuntu http://first/ubuntu",
		"install -y jq | http://first/ubuntu http://down/ubuntu http://third/ubuntu",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("apt-get calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
}
