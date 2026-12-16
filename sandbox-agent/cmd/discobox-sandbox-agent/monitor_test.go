package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/monitors"
)

const repoMonitor = `#!/bin/sh
#---
# name: Repository
# description: Watches a repository
# interval: 60s
# options:
# - {name: repo, required: true, description: owner/name}
# - {name: pr, description: PR numbers}
#---
echo hi
`

func testMonitorEnv(t *testing.T) monitorEnv {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	env := monitorEnv{
		dirs:       monitors.HomeDirs(home),
		home:       home,
		builtinDir: filepath.Join(root, "builtin"),
		sourceRoot: filepath.Join(root, "src"),
		now:        func() time.Time { return now },
		ctx:        context.Background(),
	}
	write := func(dir, name, body string) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(env.builtinDir, "10-github-repo.sh", repoMonitor)
	write(filepath.Join(env.sourceRoot, monitors.DirName), "hello.sh", "#!/bin/sh\n#---\n# description: says hello\n#---\necho hello\n")
	return env
}

func runMonitorCmd(t *testing.T, env monitorEnv, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := monitor(env, args, &out)
	return out.String(), err
}

func TestMonitorListShowsBothDirectories(t *testing.T) {
	env := testMonitorEnv(t)
	out, err := runMonitorCmd(t, env, "list")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"github-repo", "image", "every 1m0s", "repo*,pr", "hello", "repo", "streaming"} {
		if !strings.Contains(out, want) {
			t.Errorf("list does not say %q:\n%s", want, out)
		}
	}
}

func TestMonitorEnableRecordsTheInstanceAndRefusesWhatItCannotRun(t *testing.T) {
	env := testMonitorEnv(t)
	out, err := runMonitorCmd(t, env, "enable", "github-repo", "--name", "pr-412", "-o", "repo=a/b,pr=412")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "enabled pr-412") || !strings.Contains(out, "A pop already running delivers them") {
		t.Fatalf("enable said:\n%s", out)
	}
	inst, err := monitors.ReadInstance(env.dirs, "pr-412")
	if err != nil {
		t.Fatal(err)
	}
	// Every monitor runs in the repository, the image's included.
	if inst.Monitor != "github-repo" || inst.Options["pr"] != "412" || inst.Workdir != env.sourceRoot || !inst.Builtin || inst.ID == "" {
		t.Fatalf("instance = %+v", inst)
	}
	// The same again changes nothing; other options under the name are refused.
	if out, err := runMonitorCmd(t, env, "enable", "github-repo", "--name", "pr-412", "-o", "pr=412", "-o", "repo=a/b"); err != nil || !strings.Contains(out, "already enabled") {
		t.Fatalf("same enable = %q, %v", out, err)
	}
	if _, err := runMonitorCmd(t, env, "enable", "github-repo", "--name", "pr-412", "-o", "repo=a/b,pr=9"); err == nil || !strings.Contains(err.Error(), "--name") || !strings.Contains(err.Error(), "--update") {
		t.Fatalf("enable over another instance = %v", err)
	}
	// --update gives the instance the new options, and keeps it.
	out, err = runMonitorCmd(t, env, "enable", "github-repo", "--name", "pr-412", "--update", "-o", "repo=a/b,pr=412,413")
	if err != nil || !strings.Contains(out, "updated pr-412") {
		t.Fatalf("enable --update = %q, %v", out, err)
	}
	if updated, _ := monitors.ReadInstance(env.dirs, "pr-412"); updated.ID != inst.ID || updated.Options["pr"] != "412,413" {
		t.Fatalf("updated instance = %+v, was %+v", updated, inst)
	}
	if _, err := runMonitorCmd(t, env, "enable", "hello", "--name", "pr-412", "--update"); err == nil || !strings.Contains(err.Error(), "not its monitor") {
		t.Fatalf("enable --update of another monitor = %v", err)
	}
	if _, err := runMonitorCmd(t, env, "enable", "github-repo", "-o", "issues=1"); err == nil || !strings.Contains(err.Error(), "requires repo") {
		t.Fatalf("enable with a wrong option = %v", err)
	}
	if _, err := runMonitorCmd(t, env, "enable", "nope"); err == nil || !strings.Contains(err.Error(), "github-repo, hello") {
		t.Fatalf("enable of an unknown monitor = %v", err)
	}
	// Without a repository, a monitor runs in home.
	env.sourceRoot = ""
	if _, err := runMonitorCmd(t, env, "enable", "github-repo", "--name", "nosrc", "-o", "repo=a/b"); err != nil {
		t.Fatal(err)
	}
	if inst, _ := monitors.ReadInstance(env.dirs, "nosrc"); inst.Workdir != env.home {
		t.Fatalf("a monitor with no repository runs in %q", inst.Workdir)
	}
}

func TestMonitorStatusListsInstancesAndPendingEvents(t *testing.T) {
	env := testMonitorEnv(t)
	if _, err := runMonitorCmd(t, env, "enable", "github-repo", "-o", "repo=a/b"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.dirs.Queue("").Add(monitors.Event{Instance: "github-repo", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	out, err := runMonitorCmd(t, env, "status")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"github-repo", "starting", "repo=a/b", "1 events pending"} {
		if !strings.Contains(out, want) {
			t.Errorf("status does not say %q:\n%s", want, out)
		}
	}
	if _, err := runMonitorCmd(t, env, "status", "nope"); !errors.Is(err, monitors.ErrNotEnabled) {
		t.Fatalf("status of an unknown instance = %v", err)
	}
}

func TestMonitorEmitPopAndRead(t *testing.T) {
	env := testMonitorEnv(t)
	body := filepath.Join(t.TempDir(), "body.txt")
	if err := os.WriteFile(body, []byte("the whole log\nline two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runMonitorCmd(t, env, "emit", "--title", "tests done", "--kind", "build.done", "--body-file", body); err != nil || !strings.Contains(out, "queued e1") {
		t.Fatalf("emit = %q, %v", out, err)
	}
	out, err := runMonitorCmd(t, env, "peek")
	if err != nil || !strings.Contains(out, "e1") || !strings.Contains(out, "1 pending, none taken") {
		t.Fatalf("peek = %q, %v", out, err)
	}
	out, err = runMonitorCmd(t, env, "pop")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"e1", "emit", "build.done", "tests done", "body 23 B", "1 popped, 0 pending"} {
		if !strings.Contains(out, want) {
			t.Errorf("pop does not say %q:\n%s", want, out)
		}
	}
	if out, _ := runMonitorCmd(t, env, "pop"); !strings.Contains(out, "no events pending") {
		t.Fatalf("second pop = %q", out)
	}
	out, err = runMonitorCmd(t, env, "read", "e1")
	if err != nil || !strings.Contains(out, "line two") || !strings.Contains(out, "kind:     build.done") {
		t.Fatalf("read = %q, %v", out, err)
	}
}

func TestMonitorPopJSONCarriesHeadersNotBodies(t *testing.T) {
	env := testMonitorEnv(t)
	if _, err := env.dirs.Queue("").Add(monitors.Event{Instance: "a", Title: "t", Body: "secret detail"}); err != nil {
		t.Fatal(err)
	}
	out, err := runMonitorCmd(t, env, "pop", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var head header
	if err := json.Unmarshal([]byte(out), &head); err != nil {
		t.Fatalf("pop --json = %q: %v", out, err)
	}
	if head.ID != "e1" || head.BodyBytes != len("secret detail") || strings.Contains(out, "secret detail") {
		t.Fatalf("header = %+v from %q", head, out)
	}
}

func TestMonitorPopWaitReturnsWhenAnEventArrivesOrItsTimeEnds(t *testing.T) {
	env := testMonitorEnv(t)
	start := time.Now()
	out, err := runMonitorCmd(t, env, "pop", "--wait=200ms")
	if err != nil || !strings.Contains(out, "no events in 200ms") || time.Since(start) < 200*time.Millisecond {
		t.Fatalf("pop --wait=200ms = %q, %v after %v", out, err, time.Since(start))
	}
	// Add goes on writing into events/pending (its .seq file) after the event
	// it links in wakes the pop, so the test waits for it to return: a writer
	// still there when t.TempDir is removed fails the cleanup on Windows.
	added := make(chan error, 1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, err := env.dirs.Queue("").Add(monitors.Event{Instance: "a", Title: "arrived"})
		added <- err
	}()
	out, err = runMonitorCmd(t, env, "pop", "--wait")
	if addErr := <-added; addErr != nil {
		t.Fatalf("add: %v", addErr)
	}
	if err != nil || !strings.Contains(out, "arrived") {
		t.Fatalf("pop --wait = %q, %v", out, err)
	}
}

// A popped event is off the queue, so pop --follow must write each batch to
// its writer at once, with no later event to push it out: a reader killed
// while it sat in a buffer would lose it (#2075). This pins monitorPop;
// that the command hands it os.Stdout unbuffered is pinned by a comment
// there and sandbox-agent/REVIEW.md.
func TestMonitorPopFollowWritesEachEventBeforeTheNext(t *testing.T) {
	env := testMonitorEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	env.ctx = ctx
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- monitor(env, []string{"pop", "--follow"}, w); w.Close() }()
	// Registered after t.TempDir's cleanup, so it runs first: pop must have
	// stopped watching the queue before its directory is removed, or Windows
	// fails the removal on top of whatever failed the test.
	stopped := false
	var popErr error
	stop := func() error {
		if !stopped {
			stopped = true
			cancel()
			popErr = <-done
			r.Close()
		}
		return popErr
	}
	t.Cleanup(func() { _ = stop() })

	ev, err := env.dirs.Queue("").Add(monitors.Event{Instance: "emit", Title: "only one"})
	if err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(r).ReadString('\n')
		lines <- line
	}()
	select {
	case line := <-lines:
		if !strings.HasPrefix(line, ev.ID+" ") {
			t.Fatalf("first line = %q, want event %s (pop --follow: %v)", line, ev.ID, stop())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("event %s popped but not written with no later event", ev.ID)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestMonitorDisableSaysWhatIsStillPending(t *testing.T) {
	env := testMonitorEnv(t)
	if _, err := runMonitorCmd(t, env, "enable", "hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.dirs.Queue("").Add(monitors.Event{Instance: "hello", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	out, err := runMonitorCmd(t, env, "disable", "hello")
	if err != nil || !strings.Contains(out, "1 of its events are still pending") {
		t.Fatalf("disable = %q, %v", out, err)
	}
	if _, err := runMonitorCmd(t, env, "disable", "hello"); !errors.Is(err, monitors.ErrNotEnabled) {
		t.Fatalf("disable again = %v", err)
	}
}

func TestMonitorTestPrintsEventsAndEnablesNothing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs a shell script by its path, which Windows cannot")
	}
	env := testMonitorEnv(t)
	out, err := runMonitorCmd(t, env, "test", "hello")
	if err != nil {
		t.Fatal(err)
	}
	var ev monitors.Event
	if err := json.Unmarshal([]byte(out), &ev); err != nil || ev.Title != "hello" {
		t.Fatalf("test printed %q: %v", out, err)
	}
	if instances, _ := monitors.Enabled(env.dirs); len(instances) != 0 {
		t.Fatalf("test enabled %v", instances)
	}
	if n, _ := env.dirs.Queue("").Count(monitors.Filter{}); n != 0 {
		t.Fatalf("test queued %d events", n)
	}
}

func TestMonitorEnablesAScriptByItsPath(t *testing.T) {
	env := testMonitorEnv(t)
	// A skill's own monitor: beside its SKILL.md, reached through a link as a
	// skills source's skill is.
	checkout := t.TempDir()
	dir := filepath.Join(checkout, "lead", "monitors")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "10-disk.sh"), []byte("#!/bin/sh\n#---\n# description: free disk\n# interval: 5m\n# options:\n# - {name: min, required: true}\n#---\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(env.home, ".claude", "skills")
	if err := os.MkdirAll(skills, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(checkout, "lead"), filepath.Join(skills, "lead")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(skills, "lead", "monitors", "10-disk.sh")

	// It is not discovered: list shows the declaration directories only.
	if out, err := runMonitorCmd(t, env, "list"); err != nil || strings.Contains(out, "disk") {
		t.Fatalf("list = %q, %v", out, err)
	}
	if _, err := runMonitorCmd(t, env, "enable", path); err == nil || !strings.Contains(err.Error(), "requires min") {
		t.Fatalf("enable by path without its required option = %v", err)
	}
	out, err := runMonitorCmd(t, env, "enable", path, "-o", "min=10G")
	if err != nil || !strings.Contains(out, "enabled disk") {
		t.Fatalf("enable by path = %q, %v", out, err)
	}
	// The link is kept, so an edit in the checkout reaches the instance.
	if inst, _ := monitors.ReadInstance(env.dirs, "disk"); inst.Path != path || inst.Monitor != "disk" || inst.Builtin || inst.Workdir != env.sourceRoot {
		t.Fatalf("instance = %+v", inst)
	}
	if out, err := runMonitorCmd(t, env, "enable", path, "--update", "-o", "min=20G"); err != nil || !strings.Contains(out, "updated disk") {
		t.Fatalf("enable --update by path = %q, %v", out, err)
	}
	if out, err := runMonitorCmd(t, env, "show", path); err != nil || !strings.Contains(out, "from:  path") || !strings.Contains(out, "enabled as disk") {
		t.Fatalf("show by path = %q, %v", out, err)
	}
	if _, err := runMonitorCmd(t, env, "enable", filepath.Join(skills, "lead", "monitors")); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("enable of a directory = %v", err)
	}
	if _, err := runMonitorCmd(t, env, "enable", "./nope.sh"); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("enable of a missing path = %v", err)
	}
}

func TestMonitorTestSinceGivesTheFirstRunABaselineInThePast(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs a shell script by its path, which Windows cannot")
	}
	env := testMonitorEnv(t)
	dir := filepath.Join(env.sourceRoot, monitors.DirName)
	if err := os.WriteFile(filepath.Join(dir, "recent.sh"), []byte("#!/bin/sh\n#---\n# since: true\n#---\necho \"from $DISCOBOX_MONITOR_SINCE\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runMonitorCmd(t, env, "test", "recent", "--since", "2h")
	if err != nil {
		t.Fatal(err)
	}
	var ev monitors.Event
	if err := json.Unmarshal([]byte(out), &ev); err != nil || ev.Title != "from "+now.Add(-2*time.Hour).UTC().Format(time.RFC3339) {
		t.Fatalf("test --since printed %q: %v", out, err)
	}
	// A monitor that does not declare it would print nothing, which reads as
	// nothing having happened: it is refused.
	if _, err := runMonitorCmd(t, env, "test", "hello", "--since", "2h"); err == nil || !strings.Contains(err.Error(), "since: true") {
		t.Fatalf("test --since of a monitor without since = %v", err)
	}
}

func TestMonitorUsageErrors(t *testing.T) {
	env := testMonitorEnv(t)
	for _, args := range [][]string{{}, {"bogus"}, {"enable"}, {"read"}, {"pop", "extra"}, {"emit"}} {
		var u usageError
		if _, err := runMonitorCmd(t, env, args...); !errors.As(err, &u) {
			t.Errorf("%v = %v, want a usage error", args, err)
		}
	}
}

func TestMonitorPrintsNoControlCharacterAThirdPartyWrote(t *testing.T) {
	env := testMonitorEnv(t)
	hostile := "\x1b]52;c;cGF3bmVk\x07title\x1b[2J"
	if _, err := env.dirs.Queue("").Add(monitors.Event{Instance: "a", Kind: "k\x1b", Title: hostile, URL: "https://x/\x9b", Body: "line one\n\x1b]7501;idle\x07line two\ttab"}); err != nil {
		t.Fatal(err)
	}
	peek, err := runMonitorCmd(t, env, "peek")
	if err != nil {
		t.Fatal(err)
	}
	read, err := runMonitorCmd(t, env, "read", "e1")
	if err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"peek": peek, "read": read} {
		for _, r := range out {
			if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r < 0xa0) {
				t.Fatalf("%s printed control character %#x:\n%q", name, r, out)
			}
		}
	}
	if !strings.Contains(read, `\x1b]52;c;cGF3bmVk\x07title`) || !strings.Contains(read, "line one\n") || !strings.Contains(read, "line two\ttab") {
		t.Fatalf("read did not show the escapes, or lost the body's lines:\n%s", read)
	}
}

// runInstance runs an enabled instance's runner to its end, as its exec would.
func runInstance(t *testing.T, env monitorEnv, name string) {
	t.Helper()
	inst, err := monitors.ReadInstance(env.dirs, name)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := (&monitors.Runner{Dirs: env.dirs, Instance: inst}).Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestMonitorTwoQueuesEachDeliverOnlyToThePopThatNamesThem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs a shell script by its path")
	}
	env := testMonitorEnv(t)
	for _, q := range []string{"loop", "chat"} {
		out, err := runMonitorCmd(t, env, "enable", "hello", "--name", q+"-hello", "--queue", q)
		if err != nil || !strings.Contains(out, "on queue "+q) || !strings.Contains(out, "pop --queue "+q) {
			t.Fatalf("enable on %s = %q, %v", q, out, err)
		}
		runInstance(t, env, q+"-hello")
	}
	// A pop naming no queue reads the default, which neither fed.
	if out, err := runMonitorCmd(t, env, "pop"); err != nil || !strings.Contains(out, "no events pending") {
		t.Fatalf("pop of the default queue = %q, %v", out, err)
	}
	for _, q := range []string{"loop", "chat"} {
		out, err := runMonitorCmd(t, env, "pop", "--queue", q, "--json")
		if err != nil {
			t.Fatal(err)
		}
		var head header
		if err := json.Unmarshal([]byte(out), &head); err != nil || strings.Count(out, "\n") != 1 {
			t.Fatalf("pop --queue %s = %q, %v", q, out, err)
		}
		if head.Instance != q+"-hello" || head.ID != q+"/e1" {
			t.Fatalf("pop --queue %s took %+v", q, head)
		}
		// The id it was shown reads the event back, with no --queue.
		if out, err := runMonitorCmd(t, env, "read", head.ID); err != nil || !strings.HasPrefix(out, q+"/e1 ") || !strings.Contains(out, "title:    hello") {
			t.Fatalf("read %s = %q, %v", head.ID, out, err)
		}
	}
	// Both instances ended themselves; a pop by name still knows their queue.
	if _, err := runMonitorCmd(t, env, "pop", "--name", "chat-hello"); err == nil || !strings.Contains(err.Error(), "--queue chat --name chat-hello") {
		t.Fatalf("pop --name of an instance that ended on queue chat = %v", err)
	}
	// Status still says which queue each was on.
	out, err := runMonitorCmd(t, env, "status")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"QUEUE", "chat-hello  hello    chat", "loop-hello  hello    loop", "0 events pending"} {
		if !strings.Contains(out, want) {
			t.Errorf("status does not say %q:\n%s", want, out)
		}
	}
}

func TestMonitorWithNoQueueNamedBehavesAsBefore(t *testing.T) {
	env := testMonitorEnv(t)
	if _, err := runMonitorCmd(t, env, "enable", "github-repo", "-o", "repo=a/b"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(env.dirs.Enabled, "github-repo.json"))
	if err != nil || strings.Contains(string(data), "queue") {
		t.Fatalf("enabled file = %s, %v; the default queue is written as none", data, err)
	}
	if out, err := runMonitorCmd(t, env, "emit", "--title", "t", "--name", "github-repo"); err != nil || out != "queued e1\n" {
		t.Fatalf("emit = %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(env.home, ".discobox", "events", "pending", "e1.json")); err != nil {
		t.Fatalf("the default queue's event is not where it was: %v", err)
	}
	out, err := runMonitorCmd(t, env, "status", "--json")
	if err != nil || !strings.Contains(out, `"queue":"default"`) {
		t.Fatalf("status --json = %q, %v", out, err)
	}
	if out, _ := runMonitorCmd(t, env, "status"); !strings.HasSuffix(out, "\n1 events pending\n") {
		t.Fatalf("status closing line:\n%s", out)
	}
	if out, err := runMonitorCmd(t, env, "pop", "--name", "github-repo"); err != nil || !strings.Contains(out, "e1 ") || !strings.Contains(out, "1 popped, 0 pending") {
		t.Fatalf("pop = %q, %v", out, err)
	}
	if _, err := os.Stat(env.dirs.Queues); !os.IsNotExist(err) {
		t.Fatalf("a box naming no queue made %s: %v", env.dirs.Queues, err)
	}
}

func TestMonitorPopRefusesAnInstanceOnAnotherQueueAndWarnsOfAnUnfedOne(t *testing.T) {
	env := testMonitorEnv(t)
	var warnings bytes.Buffer
	env.stderr = &warnings
	if _, err := runMonitorCmd(t, env, "enable", "github-repo", "--name", "slack", "--queue", "chat", "-o", "repo=a/b"); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"pop", "peek"} {
		if _, err := runMonitorCmd(t, env, verb, "--name", "slack"); err == nil || !strings.Contains(err.Error(), "--queue chat --name slack") {
			t.Fatalf("%s --name slack with no queue = %v", verb, err)
		}
	}
	// Named, it reads; a queue the instance feeds is not warned of.
	if out, err := runMonitorCmd(t, env, "pop", "--queue", "chat", "--name", "slack"); err != nil || !strings.Contains(out, "no events pending in queue chat") || warnings.Len() != 0 {
		t.Fatalf("pop --queue chat = %q, %v; warned %q", out, err, warnings.String())
	}
	// A queue nothing feeds and nothing is pending in is read, with a warning.
	if out, err := runMonitorCmd(t, env, "pop", "--queue", "chta"); err != nil || !strings.Contains(out, "no events pending in queue chta") {
		t.Fatalf("pop --queue chta = %q, %v", out, err)
	}
	if !strings.Contains(warnings.String(), "no enabled instance sends events to queue chta") {
		t.Fatalf("warned %q", warnings.String())
	}
	warnings.Reset()
	// One only emit writes to is not warned of once it has events.
	if out, err := runMonitorCmd(t, env, "emit", "--queue", "build", "--title", "done"); err != nil || out != "queued build/e1\n" {
		t.Fatalf("emit --queue build = %q, %v", out, err)
	}
	if out, err := runMonitorCmd(t, env, "peek", "--queue", "build"); err != nil || !strings.Contains(out, "build/e1") || warnings.Len() != 0 {
		t.Fatalf("peek --queue build = %q, %v; warned %q", out, err, warnings.String())
	}
	for _, bad := range [][]string{{"pop", "--queue", "../x"}, {"emit", "--title", "t", "--queue", "A"}, {"enable", "hello", "--queue", ""}} {
		var u usageError
		if _, err := runMonitorCmd(t, env, bad...); !errors.As(err, &u) {
			t.Errorf("%v = %v, want a usage error", bad, err)
		}
	}
}

func TestMonitorUpdateMovesAnInstanceOnlyWhenItNamesAQueue(t *testing.T) {
	env := testMonitorEnv(t)
	if _, err := runMonitorCmd(t, env, "enable", "github-repo", "--name", "w", "-o", "repo=a/b"); err != nil {
		t.Fatal(err)
	}
	// Another queue without --update is refused, and the hint leads to a
	// name of its own rather than to moving this one.
	if _, err := runMonitorCmd(t, env, "enable", "github-repo", "--name", "w", "--queue", "chat", "-o", "repo=a/b"); err == nil || !strings.Contains(err.Error(), "pass --name to enable your own on queue chat") || !strings.Contains(err.Error(), "whoever pops queue default") {
		t.Fatalf("enable on another queue without --update = %v", err)
	}
	out, err := runMonitorCmd(t, env, "enable", "github-repo", "--name", "w", "--update", "--queue", "chat", "-o", "repo=a/b")
	if err != nil || !strings.Contains(out, "discobox-monitor pop --queue default --name w") {
		t.Fatalf("move = %q, %v", out, err)
	}
	// Widened without --queue, it stays where it was moved.
	out, err = runMonitorCmd(t, env, "enable", "github-repo", "--name", "w", "--update", "-o", "repo=a/b,pr=1")
	if err != nil || !strings.Contains(out, "on queue chat") || strings.Contains(out, "What it queued before") {
		t.Fatalf("update with no queue = %q, %v", out, err)
	}
	if inst, _ := monitors.ReadInstance(env.dirs, "w"); inst.Queue != "chat" || inst.Options["pr"] != "1" {
		t.Fatalf("instance = %+v", inst)
	}
	// Its events are on chat, and so is where disable points.
	if _, err := env.dirs.Queue("chat").Add(monitors.Event{Instance: "w", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.dirs.Queue("").Add(monitors.Event{Instance: "x", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	out, err = runMonitorCmd(t, env, "status")
	if err != nil || !strings.Contains(out, "2 events pending: default 1, chat 1") {
		t.Fatalf("status = %q, %v", out, err)
	}
	if out, err := runMonitorCmd(t, env, "disable", "w"); err != nil || !strings.Contains(out, "pop --queue chat --name w") {
		t.Fatalf("disable = %q, %v", out, err)
	}
}
