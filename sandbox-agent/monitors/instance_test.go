package monitors

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnableIsIdempotentAndNeverReplacesAnInstance(t *testing.T) {
	d := HomeDirs(t.TempDir())
	inst := Instance{Name: "pr-412", Monitor: "github-repo", Options: map[string]string{"repo": "a/b", "pr": "412"}}
	enabled, err := Enable(d, inst, EnableOptions{})
	if err != nil || enabled.Result != Created {
		t.Fatalf("first enable = %v, %v", enabled.Result, err)
	}
	enabled, err = Enable(d, inst, EnableOptions{})
	if err != nil || enabled.Result != Unchanged {
		t.Fatalf("same enable again = %v, %v; want nothing changed", enabled.Result, err)
	}
	other := inst
	other.Options = map[string]string{"repo": "a/b", "pr": "413"}
	if _, err := Enable(d, other, EnableOptions{}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("enable with other options = %v, want ErrNameTaken", err)
	}
	got, err := ReadInstance(d, "pr-412")
	if err != nil || got.Options["pr"] != "412" {
		t.Fatalf("instance = %+v, %v", got, err)
	}
}

func TestEnableUpdateChangesOptionsKeepingTheInstanceAndItsState(t *testing.T) {
	d := HomeDirs(t.TempDir())
	inst := Instance{Name: "lead", Monitor: "github-repo", Options: map[string]string{"repo": "a/b", "pr": "412"}}
	if _, err := Enable(d, inst, EnableOptions{Update: true}); err != nil {
		t.Fatal(err)
	}
	before, err := ReadInstance(d, "lead")
	if err != nil {
		t.Fatal(err)
	}
	baseline := filepath.Join(d.MonitorStateDir("lead", before.ID), "since")
	if err := os.MkdirAll(filepath.Dir(baseline), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baseline, []byte("then"), 0o644); err != nil {
		t.Fatal(err)
	}

	grown := inst
	grown.Options = map[string]string{"repo": "a/b", "pr": "412,413"}
	if enabled, err := Enable(d, grown, EnableOptions{Update: true}); err != nil || enabled.Result != Updated {
		t.Fatalf("enable --update = %v, %v; want Updated", enabled.Result, err)
	}
	after, err := ReadInstance(d, "lead")
	if err != nil {
		t.Fatal(err)
	}
	if after.ID != before.ID || after.Options["pr"] != "412,413" || after.UpdatedAt == nil || !after.EnabledAt.Equal(before.EnabledAt) {
		t.Fatalf("updated instance = %+v, was %+v", after, before)
	}
	if data, err := os.ReadFile(baseline); err != nil || string(data) != "then" {
		t.Fatalf("state after update = %q, %v; want it kept", data, err)
	}
	if enabled, err := Enable(d, grown, EnableOptions{Update: true}); err != nil || enabled.Result != Unchanged {
		t.Fatalf("same update again = %v, %v; want Unchanged", enabled.Result, err)
	}

	// An update resolves the declaration again: a repository's copy now
	// replacing the skill's is what the instance runs.
	moved := grown
	moved.Path = "/repo/.discobox/monitors/github-repo.sh"
	if enabled, err := Enable(d, moved, EnableOptions{Update: true}); err != nil || enabled.Result != Updated {
		t.Fatalf("enable --update with a new declaration = %v, %v; want Updated", enabled.Result, err)
	}
	if got, _ := ReadInstance(d, "lead"); got.Path != moved.Path || got.ID != before.ID {
		t.Fatalf("instance after a new declaration = %+v", got)
	}
	// Without --update, the same options naming another script of that id —
	// a skill's, named by its path — are refused, not taken for this one.
	if _, err := Enable(d, grown, EnableOptions{}); !errors.Is(err, ErrNameTaken) || !strings.Contains(err.Error(), "running "+moved.Path) {
		t.Fatalf("plain enable of another script = %v; want ErrNameTaken naming the script it runs", err)
	}
	if enabled, err := Enable(d, moved, EnableOptions{}); err != nil || enabled.Result != Unchanged {
		t.Fatalf("plain enable of what runs = %v, %v; want Unchanged", enabled.Result, err)
	}

	other := grown
	other.Monitor = "url"
	if _, err := Enable(d, other, EnableOptions{Update: true}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("enable --update of another monitor = %v, want ErrNameTaken", err)
	}
}

func TestANewInstanceStartsFromEmptyState(t *testing.T) {
	d := HomeDirs(t.TempDir())
	stale := filepath.Join(d.MonitorStateDir("ci", "old"), "since")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("yesterday"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Enable(d, Instance{Name: "ci", Monitor: "github-repo"}, EnableOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a previous instance's state survived a new enable: %v", err)
	}
}

func TestDisableRemovesTheInstanceAndItsState(t *testing.T) {
	d := HomeDirs(t.TempDir())
	if _, err := Enable(d, Instance{Name: "ci", Monitor: "github-repo"}, EnableOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(d.MonitorStateDir("ci", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Disable(d, "ci"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.InstanceStateDir("ci")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state left behind: %v", err)
	}
	if err := Disable(d, "ci"); !errors.Is(err, ErrNotEnabled) {
		t.Fatalf("second disable = %v, want ErrNotEnabled", err)
	}
	if instances, problems := Enabled(d); len(instances) != 0 || len(problems) != 0 {
		t.Fatalf("enabled = %v, %v", instances, problems)
	}
}

func TestEnableRefusesANameThatCannotBeAFile(t *testing.T) {
	d := HomeDirs(t.TempDir())
	for _, name := range []string{"", "../x", "Has-Caps", "a/b", ".hidden"} {
		if _, err := Enable(d, Instance{Name: name, Monitor: "m"}, EnableOptions{}); err == nil {
			t.Errorf("name %q was accepted", name)
		}
	}
}

func TestEnableKeepsAnInstancesQueueUnlessAnUpdateMovesIt(t *testing.T) {
	d := HomeDirs(t.TempDir())
	inst := Instance{Name: "slack", Monitor: "file", Path: "/m/file.sh", Options: map[string]string{"path": "a"}, Queue: "chat"}
	if enabled, err := Enable(d, inst, EnableOptions{}); err != nil || enabled.Result != Created {
		t.Fatalf("enable = %v, %v", enabled.Result, err)
	}
	created, err := ReadInstance(d, "slack")
	if err != nil || created.Queue != "chat" {
		t.Fatalf("instance = %+v, %v", created, err)
	}
	// Enabled the same, on the same queue, nothing changes; on another,
	// it is refused without --update, naming the queue it is on.
	if enabled, err := Enable(d, inst, EnableOptions{}); err != nil || enabled.Result != Unchanged {
		t.Fatalf("same enable = %v, %v", enabled.Result, err)
	}
	onDefault := inst
	onDefault.Queue = DefaultQueue
	if _, err := Enable(d, onDefault, EnableOptions{}); !errors.Is(err, ErrNameTaken) || !strings.Contains(err.Error(), "on queue chat") {
		t.Fatalf("enable on another queue = %v", err)
	}
	// An update that names no queue keeps it, whatever the instance given
	// says, while its options are replaced.
	grown := onDefault
	grown.Options = map[string]string{"path": "b"}
	enabled, err := Enable(d, grown, EnableOptions{Update: true, KeepQueue: true})
	if err != nil || enabled.Result != Updated || enabled.Previous.Queue != "chat" {
		t.Fatalf("update keeping the queue = %v, %+v, %v", enabled.Result, enabled.Previous, err)
	}
	if kept, _ := ReadInstance(d, "slack"); kept.Queue != "chat" || kept.Options["path"] != "b" || kept.ID != created.ID {
		t.Fatalf("after an update keeping the queue: %+v", kept)
	}
	// An update naming a queue moves it, keeping its ID; the default is
	// written as no queue at all.
	enabled, err = Enable(d, onDefault, EnableOptions{Update: true})
	if err != nil || enabled.Result != Updated || enabled.Previous.Queue != "chat" {
		t.Fatalf("update moving the queue = %v, %+v, %v", enabled.Result, enabled.Previous, err)
	}
	data, _ := os.ReadFile(d.enabledFile("slack"))
	if moved, _ := ReadInstance(d, "slack"); moved.Queue != "" || moved.ID != created.ID || strings.Contains(string(data), `"queue"`) {
		t.Fatalf("after a move to the default queue: %+v\n%s", moved, data)
	}
	if _, err := Enable(d, Instance{Name: "x", Monitor: "file", Queue: "../up"}, EnableOptions{}); err == nil {
		t.Fatal("enable on an invalid queue is no error")
	}
}

func TestAnInstanceFileNamingAnInvalidQueueIsUnreadable(t *testing.T) {
	d := HomeDirs(t.TempDir())
	if err := os.MkdirAll(d.Enabled, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.enabledFile("bad"), []byte(`{"id":"1","monitor":"m","queue":"../../etc"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadInstance(d, "bad"); err == nil {
		t.Fatal("an instance on queue ../../etc was read")
	}
}
