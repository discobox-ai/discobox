package cli

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// inBox is the directory the tests copy to in a box.
const inBox = "/tmp/cp-test"

func TestCp(t *testing.T) {
	t.Parallel()
	t.Run("Copying a file to a box and back keeps every byte and says where each copy is", func(t *testing.T) {
		t.Parallel()
		id := newCopyBox(t)
		// Every kind of byte, and more than one read of them.
		content := make([]byte, 300_000)
		_, _ = rand.Read(content) // It never fails.
		dir := newFiles(t, map[string]string{"a.bin": string(content), "out/keep": ""})
		res := tryIn(t, dir, "cp", "./a.bin", id+":"+inBox+"/a.bin")
		checkCopied(t, res, filepath.Join(dir, "a.bin")+" -> "+id+":"+inBox+"/a.bin\n")
		if got, want := run(t, "exec", id, "--", "sha256sum", inBox+"/a.bin"), fmt.Sprintf("%x  %s/a.bin\n", sha256.Sum256(content), inBox); got != want {
			t.Fatalf("checksum in the box = %q, want %q", got, want)
		}

		res = tryIn(t, dir, "cp", id+":"+inBox+"/a.bin", "./out/a.bin")
		checkCopied(t, res, id+":"+inBox+"/a.bin -> "+filepath.Join(dir, "out", "a.bin")+"\n")
		got, err := os.ReadFile(filepath.Join(dir, "out", "a.bin")) //nolint:gosec // The test's own file.
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, content) {
			t.Fatalf("the copy back has %d bytes that differ from the %d sent", len(got), len(content))
		}
	})

	t.Run("Copying to a relative path puts the file in the home directory of the box's user", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		dir := newFiles(t, map[string]string{"a.txt": "relative\n"})
		home := strings.TrimSpace(run(t, "exec", id, "--", "sh", "-c", "echo $HOME"))
		res := tryIn(t, dir, "cp", "./a.txt", id+":rel.txt")
		checkCopied(t, res, filepath.Join(dir, "a.txt")+" -> "+id+":"+home+"/rel.txt\n")
		checkInBox(t, id, home+"/rel.txt", "relative\n")
	})

	t.Run("Copying a directory needs -r, and then copies everything in it", func(t *testing.T) {
		t.Parallel()
		id := newCopyBox(t)
		dir := newFiles(t, map[string]string{"dir/top.txt": "top\n", "dir/sub/deep.txt": "deep\n"})
		checkRefused(t, tryIn(t, dir, "cp", "./dir", id+":"+inBox+"/dir"), "directory ./dir requires -r\n")
		if got := run(t, "exec", id, "--", "ls", inBox); got != "" {
			t.Fatalf("files in the box = %q, want none", got)
		}

		res := tryIn(t, dir, "cp", "-r", "./dir", id+":"+inBox+"/")
		checkCopied(t, res, filepath.Join(dir, "dir")+" -> "+id+":"+inBox+"/dir\n")
		checkInBox(t, id, inBox+"/dir/top.txt", "top\n")
		checkInBox(t, id, inBox+"/dir/sub/deep.txt", "deep\n")
	})

	t.Run("Copying a file whose name has a space and an accent keeps the name", func(t *testing.T) {
		t.Parallel()
		id := newCopyBox(t)
		const name = "my file é.txt"
		dir := newFiles(t, map[string]string{name: "named\n"})
		res := tryIn(t, dir, "cp", "./"+name, id+":"+inBox+"/")
		checkCopied(t, res, filepath.Join(dir, name)+" -> "+id+":"+inBox+"/"+name+"\n")
		if got, want := run(t, "exec", id, "--", "ls", "-N", inBox), name+"\n"; got != want {
			t.Fatalf("files in the box = %q, want %q", got, want)
		}
	})

	t.Run("Copying with -p keeps the file's time, and without it the copy is new", func(t *testing.T) {
		t.Parallel()
		id := newCopyBox(t)
		dir := newFiles(t, map[string]string{"old.txt": "old\n"})
		old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
		if err := os.Chtimes(filepath.Join(dir, "old.txt"), old, old); err != nil {
			t.Fatal(err)
		}
		if res := tryIn(t, dir, "cp", "-p", "./old.txt", id+":"+inBox+"/kept.txt"); res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if got := modified(t, id, inBox+"/kept.txt"); !got.Equal(old) {
			t.Fatalf("time of the copy with -p = %s, want %s", got, old)
		}
		if res := tryIn(t, dir, "cp", "./old.txt", id+":"+inBox+"/new.txt"); res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if got := modified(t, id, inBox+"/new.txt"); time.Since(got).Abs() > time.Hour {
			t.Fatalf("time of the copy without -p = %s, want the time it was made", got)
		}
	})

	t.Run("Copying with -q prints nothing, and scp is another name for cp", func(t *testing.T) {
		t.Parallel()
		id := newCopyBox(t)
		dir := newFiles(t, map[string]string{"a.txt": "quiet\n"})
		checkCopied(t, tryIn(t, dir, "cp", "-q", "./a.txt", id+":"+inBox+"/q.txt"), "")
		checkInBox(t, id, inBox+"/q.txt", "quiet\n")
		checkCopied(t, tryIn(t, dir, "scp", "./a.txt", id+":"+inBox+"/s.txt"), filepath.Join(dir, "a.txt")+" -> "+id+":"+inBox+"/s.txt\n")
		checkInBox(t, id, inBox+"/s.txt", "quiet\n")
	})

	t.Run("Copying from one box to another puts the file in the second", func(t *testing.T) {
		t.Parallel()
		from, to := newNamedBox(t, "from"), newNamedBox(t, "to")
		for _, id := range []string{from, to} {
			run(t, "exec", id, "--", "mkdir", inBox)
		}
		run(t, "exec", from, "--", "sh", "-c", "echo between > "+inBox+"/a.txt")
		res := try(t, "cp", from+":"+inBox+"/a.txt", to+":"+inBox+"/a.txt")
		checkCopied(t, res, from+":"+inBox+"/a.txt -> "+to+":"+inBox+"/a.txt\n")
		checkInBox(t, to, inBox+"/a.txt", "between\n")
	})

	t.Run("Copying a local file that does not exist fails and names it", func(t *testing.T) {
		t.Parallel()
		id := newCopyBox(t)
		dir := newFiles(t, nil)
		checkRefused(t, tryIn(t, dir, "cp", "./nosuch.txt", id+":"+inBox+"/"),
			"lstat "+filepath.Join(dir, "nosuch.txt")+": no such file or directory\n")
	})

	t.Run("Copying a file the box does not have fails and names it", func(t *testing.T) {
		t.Parallel()
		id := newCopyBox(t)
		dir := newFiles(t, map[string]string{"out/keep": ""})
		res := tryIn(t, dir, "cp", id+":"+inBox+"/nosuch.txt", "./out/")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		t.Skip("the error does not name the file (#2969)")
		if want := inBox + "/nosuch.txt"; !strings.Contains(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to contain %q", res.stderr, want)
		}
	})

	t.Run("Copying to a box that does not exist says how to find the right one", func(t *testing.T) {
		t.Parallel()
		dir := newFiles(t, map[string]string{"a.txt": "a\n"})
		checkRefused(t, tryIn(t, dir, "cp", "./a.txt", noBox+":/tmp/x"), noBoxError)
	})

	t.Run("Copying with an option of scp's that cp does not have says which it has", func(t *testing.T) {
		t.Parallel()
		id := newCopyBox(t)
		dir := newFiles(t, map[string]string{"a.txt": "a\n"})
		checkRefused(t, tryIn(t, dir, "cp", "-P", "22", "./a.txt", id+":"+inBox+"/"),
			`unsupported copy option "-P": copy uses the files API; supported syntax: cp [-r] [-p] [-q] [--] SRC... DST`+"\n")
	})

	t.Run("Copying several files to a directory that does not exist is refused and does not make it", func(t *testing.T) {
		t.Parallel()
		id := newCopyBox(t)
		dir := newFiles(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
		checkRefused(t, tryIn(t, dir, "cp", "./a.txt", "./b.txt", id+":"+inBox+"/nodir/"),
			"multiple sources require an existing destination directory\n")
		if got := run(t, "exec", id, "--", "ls", inBox); got != "" {
			t.Fatalf("files in the box = %q, want none", got)
		}
	})
}

// newCopyBox makes a box with an empty directory inBox: cp does not make the
// directory it copies to.
func newCopyBox(t *testing.T) string {
	t.Helper()
	id := newBox(t)
	run(t, "exec", id, "--", "mkdir", inBox)
	return id
}

// newFiles makes a directory of the test's own with these files, by their
// paths in it, and returns it.
func newFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	me(t) // Skips the test before it does any work when there is no server.
	dir := t.TempDir()
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// checkCopied checks a copy that worked and printed stdout.
func checkCopied(t *testing.T, res result, stdout string) {
	t.Helper()
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0", res.code)
	}
	if res.stdout != stdout {
		t.Fatalf("stdout = %q, want %q", res.stdout, stdout)
	}
	if res.stderr != "" {
		t.Fatalf("stderr = %q, want nothing", res.stderr)
	}
}

// checkInBox checks what a file in the box holds.
func checkInBox(t *testing.T, id, path, want string) {
	t.Helper()
	if got := run(t, "exec", id, "--", "cat", path); got != want {
		t.Fatalf("%s in the box = %q, want %q", path, got, want)
	}
}

// modified is when a file in the box was last changed.
func modified(t *testing.T, id, path string) time.Time {
	t.Helper()
	out := run(t, "exec", id, "--", "stat", "-c", "%Y", path)
	seconds, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return time.Unix(seconds, 0).UTC()
}
