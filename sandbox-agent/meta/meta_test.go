package meta

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
)

func TestReadMissingFileIsEmptyMeta(t *testing.T) {
	got, taggedAt, err := New(t.TempDir(), Owner{}).Read()
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if got.Description != "" || got.Tags == nil || len(got.Tags) != 0 {
		t.Fatalf("Read() = %#v, want empty meta", got)
	}
	if !taggedAt.IsZero() {
		t.Fatalf("Read() taggedAt = %v, want zero for no file", taggedAt)
	}
}

func TestReadWhatTheSandboxWrote(t *testing.T) {
	home := t.TempDir()
	writeMetaFile(t, home, `{"description": "fix the reaper", "tags": {"wip": "", "ticket": "ENG-12"}}`)
	got, taggedAt, err := New(home, Owner{}).Read()
	if err != nil {
		t.Fatal(err)
	}
	want := sandboxmeta.Meta{Description: "fix the reaper", Tags: map[string]string{"wip": "", "ticket": "ENG-12"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Read() = %v, want %v", got, want)
	}
	if !taggedAt.IsZero() {
		t.Fatalf("Read() taggedAt = %v, want zero for a box carrying no waiting tag", taggedAt)
	}
}

// A box was given its waiting tag when the file was written with it, and an
// edit of anything else in the file afterwards, the tag's value included,
// does not move that; a different waiting tag, or the tag removed and set
// again, does (ADR 26-12-04-064 §2).
func TestReadSaysWhenTheBoxWasGivenItsWaitingTag(t *testing.T) {
	home := t.TempDir()
	file := New(home, Owner{})
	path := filepath.Join(home, sandboxmeta.RelativePath)
	write := func(content string, at time.Time) time.Time {
		t.Helper()
		writeMetaFile(t, home, content)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		_, taggedAt, err := file.Read()
		if err != nil {
			t.Fatal(err)
		}
		return taggedAt
	}
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }

	if got := write(`{"tags": {"blocked": "waiting on CI"}}`, at(0)); !got.Equal(at(0)) {
		t.Fatalf("tagged blocked: taggedAt = %v, want %v", got, at(0))
	}
	if got := write(`{"name": "reaper", "tags": {"blocked": "CI still red", "pr": "12"}}`, at(5)); !got.Equal(at(0)) {
		t.Fatalf("renamed and reworded: taggedAt = %v, want it kept at %v", got, at(0))
	}
	if got := write(`{"tags": {"needs-input": ""}}`, at(10)); !got.Equal(at(10)) {
		t.Fatalf("tagged needs-input instead: taggedAt = %v, want %v", got, at(10))
	}
	if got := write(`{"tags": {}}`, at(15)); !got.IsZero() {
		t.Fatalf("untagged: taggedAt = %v, want zero", got)
	}
	if got := write(`{"tags": {"needs-input": ""}}`, at(20)); !got.Equal(at(20)) {
		t.Fatalf("tagged again: taggedAt = %v, want %v", got, at(20))
	}
}

func TestReadInvalidFile(t *testing.T) {
	home := t.TempDir()
	writeMetaFile(t, home, `{"tags": ["wip"]}`)
	if _, _, err := New(home, Owner{}).Read(); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("Read() error = %v, want ErrInvalidFile", err)
	}
}

func TestReadRefusesAFileThatIsNotRegular(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, sandboxmeta.RelativePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := New(home, Owner{}).Read(); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("Read() error = %v, want ErrInvalidFile", err)
	}
}

// An update keeps what the sandbox wrote and the change does not name, and it
// creates ~/.discobox when the sandbox never has.
func TestUpdateMergesIntoTheFile(t *testing.T) {
	home := t.TempDir()
	file := New(home, Owner{})
	description := "fix the reaper"
	if _, _, err := file.Update(sandboxmeta.Change{Description: &description, SetTags: map[string]string{"wip": ""}}); err != nil {
		t.Fatalf("first Update() error = %v", err)
	}
	got, observedAt, err := file.Update(sandboxmeta.Change{SetTags: map[string]string{"ticket": "ENG-12"}, RemoveTags: []string{"absent"}})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	want := sandboxmeta.Meta{Description: "fix the reaper", Tags: map[string]string{"wip": "", "ticket": "ENG-12"}}
	if !reflect.DeepEqual(got, want) || observedAt.IsZero() {
		t.Fatalf("Update() = %v at %v, want %v", got, observedAt, want)
	}
	data, err := os.ReadFile(file.Path())
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\n  \"description\": \"fix the reaper\",\n  \"tags\": {\n    \"ticket\": \"ENG-12\",\n    \"wip\": \"\"\n  }\n}\n" {
		t.Fatalf("file = %q", data)
	}
	info, err := os.Stat(file.Path())
	if err != nil {
		t.Fatal(err)
	}
	// Windows keeps no POSIX mode to read back; the sandbox's own file is on Linux.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
		t.Fatalf("file mode = %v, want 0644", info.Mode().Perm())
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(file.Path()), ".meta-*")); len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

func TestUpdateRefusesAnInvalidChange(t *testing.T) {
	file := New(t.TempDir(), Owner{})
	if _, _, err := file.Update(sandboxmeta.Change{SetTags: map[string]string{"bad key": ""}}); !errors.Is(err, ErrInvalidChange) {
		t.Fatalf("Update() with an invalid key error = %v, want ErrInvalidChange", err)
	}
	if _, err := os.Stat(file.Path()); !os.IsNotExist(err) {
		t.Fatalf("a refused change wrote the file: %v", err)
	}
}

// A file somebody wrote by hand and got wrong is not overwritten: the change
// did not name what they meant, and replacing it would lose it.
func TestUpdateRefusesToReplaceAnInvalidFile(t *testing.T) {
	home := t.TempDir()
	writeMetaFile(t, home, `{"tags": {"note": 1}}`)
	_, _, err := New(home, Owner{}).Update(sandboxmeta.Change{SetTags: map[string]string{"wip": ""}})
	if !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("Update() error = %v, want ErrInvalidFile", err)
	}
	data, _ := os.ReadFile(filepath.Join(home, sandboxmeta.RelativePath))
	if !strings.Contains(string(data), `"note": 1`) {
		t.Fatalf("the invalid file was replaced: %q", data)
	}
}

// The description a sandbox was created with seeds the file once. After that
// the file is the description, including when it has been emptied.
func TestSeedWritesOnlyWhenThereIsNoFile(t *testing.T) {
	home := t.TempDir()
	file := New(home, Owner{})
	if err := file.Seed(sandboxmeta.Meta{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file.Path()); !os.IsNotExist(err) {
		t.Fatal("an empty seed wrote a file")
	}
	if err := file.Seed(sandboxmeta.Meta{Description: "created to fix the reaper"}); err != nil {
		t.Fatal(err)
	}
	got, _, err := file.Read()
	if err != nil || got.Description != "created to fix the reaper" {
		t.Fatalf("Read() after Seed() = %v, %v", got, err)
	}
	cleared := ""
	if _, _, err := file.Update(sandboxmeta.Change{Description: &cleared}); err != nil {
		t.Fatal(err)
	}
	if err := file.Seed(sandboxmeta.Meta{Description: "created to fix the reaper"}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := file.Read(); got.Description != "" {
		t.Fatalf("Seed() overwrote a description the sandbox cleared: %q", got.Description)
	}
}

// Tags the sandbox was created with seed the file with its description, and
// on the same terms: a tag removed inside the sandbox stays removed through
// every later seed, as a restart or re-create would give it.
func TestSeedWritesTagsWithTheDescription(t *testing.T) {
	home := t.TempDir()
	file := New(home, Owner{})
	seed := sandboxmeta.Meta{Description: "deliver 700", Tags: map[string]string{"repo": "a/b", "wip": ""}}
	if err := file.Seed(seed); err != nil {
		t.Fatal(err)
	}
	got, _, err := file.Read()
	if err != nil || got.Description != "deliver 700" || len(got.Tags) != 2 || got.Tags["repo"] != "a/b" {
		t.Fatalf("Read() after Seed() = %+v, %v", got, err)
	}
	if _, ok := got.Tags["wip"]; !ok {
		t.Fatalf("Seed() dropped the plain label: %+v", got.Tags)
	}
	if _, _, err := file.Update(sandboxmeta.Change{RemoveTags: []string{"wip"}}); err != nil {
		t.Fatal(err)
	}
	if err := file.Seed(seed); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := file.Read(); len(got.Tags) != 1 {
		t.Fatalf("Seed() restored a tag the sandbox removed: %+v", got.Tags)
	}

	tagsOnly := New(t.TempDir(), Owner{})
	if err := tagsOnly.Seed(sandboxmeta.Meta{Tags: map[string]string{"job": "deliver"}}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := tagsOnly.Read(); err != nil || got.Tags["job"] != "deliver" || got.Description != "" {
		t.Fatalf("Read() after a tags-only Seed() = %+v, %v", got, err)
	}
}

// A seed is meta the server recorded when it created the sandbox. One whose
// name is spelled as an ID, recorded before such names were refused, is still
// written whole, so the sandbox keeps the description and tags it was created
// with; the name is never shown (sandboxmeta.Name), and a rename replaces it.
func TestSeedWritesARecordedIDShapedName(t *testing.T) {
	file := New(t.TempDir(), Owner{})
	seed := sandboxmeta.Meta{Name: "sbx_01hqzhp60emtc2nx", Description: "fix the reaper", Tags: map[string]string{"job": "deliver"}}
	if err := file.Seed(seed); err != nil {
		t.Fatalf("Seed() = %v, want the recorded meta written", err)
	}
	got, _, err := file.Read()
	if err != nil || got.Name != seed.Name || got.Description != seed.Description || got.Tags["job"] != "deliver" {
		t.Fatalf("Read() after Seed() = %+v, %v; want the seed whole", got, err)
	}
	renamed := "Fix the reaper"
	if _, _, err := file.Update(sandboxmeta.Change{Name: &renamed}); err != nil {
		t.Fatalf("rename after seeding an ID-shaped name = %v", err)
	}
}

// The name the sandbox was created with seeds the file with its description
// and tags, and on the same terms: a rename, or a name cleared, inside the
// sandbox stays through every later seed (ADR 26-11-16-207 §4).
func TestSeedWritesTheName(t *testing.T) {
	home := t.TempDir()
	file := New(home, Owner{})
	seed := sandboxmeta.Meta{Name: "Fix login flake", Tags: map[string]string{"job": "deliver"}}
	if err := file.Seed(seed); err != nil {
		t.Fatal(err)
	}
	if got, _, err := file.Read(); err != nil || got.Name != "Fix login flake" || got.Tags["job"] != "deliver" {
		t.Fatalf("Read() after Seed() = %+v, %v", got, err)
	}
	renamed := "Fixed login flake"
	if _, _, err := file.Update(sandboxmeta.Change{Name: &renamed}); err != nil {
		t.Fatal(err)
	}
	if err := file.Seed(seed); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := file.Read(); got.Name != renamed {
		t.Fatalf("Seed() undid a rename: %q", got.Name)
	}
	cleared := ""
	if _, _, err := file.Update(sandboxmeta.Change{Name: &cleared}); err != nil {
		t.Fatal(err)
	}
	if err := file.Seed(seed); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := file.Read(); got.Name != "" {
		t.Fatalf("Seed() put back a cleared name: %q", got.Name)
	}

	nameOnly := New(t.TempDir(), Owner{})
	if err := nameOnly.Seed(sandboxmeta.Meta{Name: "Just a name"}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := nameOnly.Read(); err != nil || got.Name != "Just a name" || got.Description != "" || len(got.Tags) != 0 {
		t.Fatalf("Read() after a name-only Seed() = %+v, %v", got, err)
	}
}

func writeMetaFile(t *testing.T, home, content string) {
	t.Helper()
	path := filepath.Join(home, sandboxmeta.RelativePath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
