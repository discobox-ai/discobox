//go:build linux

package rexconformance

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// What Discobox relies on of rex's restore (ADR 26-12-12-338): the block comes
// back as a login shell under its own ID, the shell reads its profile before
// rex types anything, and what rex resumes is what it detected or was told.

// runner stands in for discobox-primary-run: a shell script that records how
// it was run and stays in the foreground.
const runner = `#!/bin/sh
echo "run $*" >>"$HOME/order"
trap : INT
if [ -e "$HOME/child" ]; then
  stand-in
else
  sleep 600
fi
`

// standIn is a harness that reports how to resume it (OSC 7577): the mac is
// the SHA-256 of the body, a colon and the block's token.
const standIn = `#!/bin/sh
echo "report $*" >>"$HOME/order"
b64() { printf %s "$1" | base64 | tr -d '\n'; }
body="pid=$$:time=$(date +%s):argv=$(b64 stand-in)"
mac=$(printf %s "$body:$OSC7577_TOKEN" | sha256sum | cut -d' ' -f1)
printf '\033]7577;%s:mac=%s\033\\' "$body" "$mac"
trap : INT
sleep 600
`

// standInRule trusts the stand-in's reports, as rex's own rules trust the
// harnesses it knows.
const standInRule = `rex.set("resume.trust.stand-in", { command = { "stand-in" } })
`

// runnerRule is the detect rule Discobox writes for a harness that does not
// report (sandbox-agent/server).
const runnerRule = `rex.set("resume.trust.discobox-runner", {
  command = { "discobox-primary-run" },
  flags = { ["--resume"] = "drop" },
  run = { "discobox-primary-run", "--resume" },
  detect = true,
})
`

// restoring is a server with restore on, a bash login shell whose profile runs
// profile, and the runner on its PATH.
func restoring(t *testing.T, profile string) *server {
	t.Helper()
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("no bash to restore into")
	}
	// A box's rex runs as the box's user, and a root rex-server records no
	// resume command for what its shells run: ci:rex runs these as the caller.
	if os.Geteuid() == 0 {
		t.Skip("rex records no resume command for a root server; run as a user")
	}
	return startServer(t, func(s *server) {
		bin := filepath.Join(s.dir, "bin")
		s.restore, s.shell, s.config = true, "/bin/bash", filepath.Join(s.dir, "init.lua")
		for path, content := range map[string]string{
			filepath.Join(bin, "discobox-primary-run"): runner,
			filepath.Join(bin, "stand-in"):             standIn,
			s.config:                                   runnerRule + standInRule,
			// Bash's login shell reads this after /etc/profile, which resets
			// PATH.
			filepath.Join(s.dir, ".bash_profile"): "PATH=" + bin + ":$PATH\n" + profile,
		} {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o700); err != nil { //nolint:gosec // The runner is run.
				t.Fatal(err)
			}
		}
	})
}

// loginShell opens a block as the agent's launcher leaves one: a login bash,
// the block staying once it exits, with an environment rex keeps.
func (s session) loginShell(t *testing.T, env map[string]any) string {
	t.Helper()
	return s.terminal(t, map[string]any{
		"shell":   "none",
		"command": []string{"/bin/bash", "-l"},
		"env":     env,
		"exit":    map[string]any{"on_completion": false},
	})
}

type resumeRecord struct {
	Program string   `json:"program"`
	Source  string   `json:"source"`
	Trusted bool     `json:"trusted"`
	Chosen  bool     `json:"chosen"`
	Rule    string   `json:"rule"`
	Command []string `json:"command"`
}

func (s session) records(t *testing.T, block string) []resumeRecord {
	t.Helper()
	var held struct {
		Records []resumeRecord `json:"records"`
	}
	s.method(t, block, "program_resume_records", nil, &held)
	return held.Records
}

// startRunner runs the runner in a block's shell, and waits for rex to detect it.
func (s session) startRunner(t *testing.T, block, home string) {
	t.Helper()
	s.method(t, block, "write", map[string]any{"data": "discobox-primary-run\n"}, nil)
	eventually(t, "the runner", func() bool { return strings.Contains(readFile(filepath.Join(home, "order")), "run \n") })
	eventually(t, "rex to detect the runner", func() bool {
		records := s.records(t, block)
		return len(records) == 1 && records[0].Trusted
	})
}

// attach is a control connection attached to the server's one session.
func attach(t *testing.T, s *server) session {
	t.Helper()
	c := openControl(t, s.socket)
	var list struct {
		Sessions []struct {
			ID string `json:"session_id"`
		} `json:"sessions"`
	}
	c.call(t, "session.list", nil, &list)
	if len(list.Sessions) != 1 {
		t.Fatalf("a restarted server lists sessions %+v, want the one it saved", list.Sessions)
	}
	c.call(t, "session.attach", map[string]any{"session_id": list.Sessions[0].ID}, nil)
	return session{control: c, id: list.Sessions[0].ID}
}

func (s session) lists(t *testing.T, block string) {
	t.Helper()
	var view json.RawMessage
	s.call(t, "session.list_blocks", map[string]any{"session_id": s.id}, &view)
	if !strings.Contains(string(view), block) {
		t.Fatalf("the restored session does not hold block %s: %s", block, view)
	}
}

// A restored block keeps its session, its ID and its env option, and is a
// login shell, not what created it. Where rex detected the runner, it types
// the rule's command once the profile has run, however long that takes, and
// the profile sees the env option.
func TestLiveRestoreResumesTheRunnerAfterTheProfile(t *testing.T) {
	// The restore hook waits this long for the agent to hand the shell back.
	const slow = 3 * time.Minute
	if testing.Short() {
		t.Skip("blocks a profile for three minutes")
	}
	s := restoring(t, `echo "profile $DISCOBOX_PROBE" >>"$HOME/order"
if [ -e "$HOME/block" ]; then sleep 180; export DISCOBOX_SECRET=restored-secret-value; echo "profile done" >>"$HOME/order"; fi
`)
	first := newSession(t, openControl(t, s.socket), "box")
	block := first.loginShell(t, map[string]any{"DISCOBOX_PROBE": "kept"})
	first.startRunner(t, block, s.dir)
	s.stop(t)

	if err := os.WriteFile(filepath.Join(s.dir, "block"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.dir, "order")); err != nil {
		t.Fatal(err)
	}
	restarted := time.Now()
	s.start(t)
	again := attach(t, s)
	if again.id != first.id {
		t.Errorf("session %s restored as %s", first.id, again.id)
	}
	again.lists(t, block)
	want := "profile kept\nprofile done\nrun --resume\n"
	for readFile(filepath.Join(s.dir, "order")) != want {
		if time.Since(restarted) > slow+time.Minute {
			t.Fatalf("rex did not run the runner after the profile: %q", readFile(filepath.Join(s.dir, "order")))
		}
		time.Sleep(time.Second)
	}
	if waited := time.Since(restarted); waited < slow {
		t.Errorf("the runner ran after %s, before the profile ended", waited)
	}

	// The secret the profile got is nowhere rex keeps its state.
	s.stop(t)
	err := filepath.WalkDir(filepath.Join(s.dir, "state"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		if strings.Contains(readFile(path), "restored-secret-value") {
			t.Errorf("%s holds a variable the profile exported", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A block with no record comes back as a plain login shell.
func TestLiveRestoreOfAShellWithNothingToResume(t *testing.T) {
	s := restoring(t, `echo "profile $DISCOBOX_PROBE" >>"$HOME/order"
`)
	first := newSession(t, openControl(t, s.socket), "box")
	block := first.loginShell(t, map[string]any{"DISCOBOX_PROBE": "kept"})
	eventually(t, "the shell", func() bool { return readFile(filepath.Join(s.dir, "order")) != "" })
	s.stop(t)
	s.start(t)
	again := attach(t, s)
	again.lists(t, block)
	eventually(t, "the restored shell", func() bool {
		return strings.Count(readFile(filepath.Join(s.dir, "order")), "profile kept\n") == 2
	})
	again.method(t, block, "write", map[string]any{"data": "echo \"argv0=$0\" >>\"$HOME/order\"\n"}, nil)
	eventually(t, "the restored shell to read a line", func() bool {
		return strings.Contains(readFile(filepath.Join(s.dir, "order")), "argv0=-bash\n")
	})
}

// A detected record outlives a killed server, and is removed, with an event,
// when the user quits the program.
func TestLiveResumeRecordsSurviveAKillAndGoWithTheProgram(t *testing.T) {
	s := restoring(t, "")
	first := newSession(t, openControl(t, s.socket), "box")
	block := first.loginShell(t, map[string]any{})
	first.startRunner(t, block, s.dir)
	// What rex saves it saves as it goes: give it a moment before the kill.
	time.Sleep(3 * time.Second)
	if err := s.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = s.cmd.Wait()
	s.cmd = nil
	// A killed server leaves its socket, which would pass for the new one's.
	if err := os.Remove(s.socket); err != nil {
		t.Fatal(err)
	}
	s.start(t)
	again := attach(t, s)
	again.lists(t, block)
	eventually(t, "the runner resumed after a kill", func() bool {
		return strings.Contains(readFile(filepath.Join(s.dir, "order")), "run --resume\n")
	})
	eventually(t, "rex to detect the resumed runner", func() bool {
		records := again.records(t, block)
		return len(records) == 1 && records[0].Trusted
	})

	again.method(t, block, "write", map[string]any{"data": "\x03"}, nil)
	again.await(t, "program_resume_changed", func(e event) bool { return e.BlockID == block && e.Name == "program_resume_changed" })
	eventually(t, "the quit runner's record to go", func() bool { return len(again.records(t, block)) == 0 })
}

// A program that reports from a login shell is trusted, and rex resumes what
// it reported.
func TestLiveRestoreResumesWhatWasReported(t *testing.T) {
	s := restoring(t, "")
	first := newSession(t, openControl(t, s.socket), "box")
	block := first.loginShell(t, map[string]any{})
	first.method(t, block, "write", map[string]any{"data": "stand-in\n"}, nil)
	eventually(t, "the report to be trusted", func() bool {
		records := first.records(t, block)
		return len(records) == 1 && records[0].Trusted && records[0].Source != "detected"
	})
	s.stop(t)
	s.start(t)
	attach(t, s)
	eventually(t, "the reported command", func() bool {
		return strings.Count(readFile(filepath.Join(s.dir, "order")), "report \n") == 2
	})
}

// A report from under a parent that is not a shell is not trusted: why the
// agent's launcher execs the login shell and never stays its parent.
func TestLiveAReportUnderAWrapperIsNotTrusted(t *testing.T) {
	s := restoring(t, "")
	first := newSession(t, openControl(t, s.socket), "box")
	block := first.loginShell(t, map[string]any{})
	first.method(t, block, "write", map[string]any{"data": "timeout --foreground 600 stand-in\n"}, nil)
	eventually(t, "the wrapped report", func() bool {
		records := first.records(t, block)
		return len(records) == 1 && !records[0].Trusted
	})
}

// The runner's detected record wins over the report of the harness under it,
// so a harness that does not report is resumed by the runner even where
// something below it does.
func TestLiveTheDetectedRunnerWinsOverItsChildsReport(t *testing.T) {
	s := restoring(t, "")
	first := newSession(t, openControl(t, s.socket), "box")
	if err := os.WriteFile(filepath.Join(s.dir, "child"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	block := first.loginShell(t, map[string]any{})
	first.method(t, block, "write", map[string]any{"data": "discobox-primary-run\n"}, nil)
	eventually(t, "both records", func() bool { return len(first.records(t, block)) == 2 })
	for _, record := range first.records(t, block) {
		if record.Chosen != (record.Source == "detected") {
			t.Errorf("records %+v, want the detected one chosen", first.records(t, block))
		}
	}
	s.stop(t)
	s.start(t)
	attach(t, s)
	eventually(t, "the runner", func() bool {
		return strings.Contains(readFile(filepath.Join(s.dir, "order")), "run --resume\n")
	})
}
