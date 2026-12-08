//go:build linux || darwin

package cliinstall

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestIsPrivateGroup(t *testing.T) {
	const passwd = `# local accounts
root:x:0:0:root:/root:/bin/bash
alice:x:1000:1000:Alice:/home/alice:/bin/bash
bob:x:1001:100:Bob:/home/bob:/bin/bash
`
	for name, tc := range map[string]struct {
		passwd, group string
		gid           uint32
		want          bool
	}{
		"the user's own group":                  {passwd, "alice:x:1000:\n", 1000, true},
		"listing the user as a member":          {passwd, "alice:x:1000:alice\n", 1000, true},
		"another member":                        {passwd, "alice:x:1000:alice,bob\n", 1000, false},
		"another name":                          {passwd, "staff:x:1000:\n", 1000, false},
		"a shared group":                        {passwd, "users:x:100:\n", 100, false},
		"another account's primary group":       {passwd + "carol:x:1002:1000::/home/carol:/bin/sh\n", "alice:x:1000:\n", 1000, false},
		"a second entry for the gid":            {passwd, "alice:x:1000:\nshared:x:1000:bob\n", 1000, false},
		"missing from the group file":           {passwd, "users:x:100:\n", 1000, false},
		"a group file deferring to NIS":         {passwd, "alice:x:1000:\n+:::\n", 1000, false},
		"a password file deferring to NIS":      {passwd + "+::::::\n", "alice:x:1000:\n", 1000, false},
		"comments, blanks and CRLF are skipped": {passwd, "# groups\n\nalice:x:1000:\r\n", 1000, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := isPrivateGroup(tc.passwd, tc.group, 1000, tc.gid); got != tc.want {
				t.Fatalf("isPrivateGroup = %v, want %v", got, tc.want)
			}
		})
	}
}

// A directory and file the user's umask 0002 left group-writable are trusted
// exactly when their group is the user's private group; writable by others,
// they never are.
func TestTrustedPathGroupWritable(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The test's own ancestors must pass for the result to be about dir.
	if err := trustedPath(dir, true); err != nil {
		t.Skipf("the temporary directory is not trusted: %v", err)
	}
	file := filepath.Join(dir, "manifest")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	private := privateGroup(uint32(os.Geteuid()), info.Sys().(*syscall.Stat_t).Gid) && noAccessACL(dir) && noAccessACL(file)
	t.Logf("group write is the user's own: %v", private)
	for _, tc := range []struct {
		dirMode, fileMode os.FileMode
		want              bool
	}{
		{0o775, 0o600, private},
		{0o700, 0o664, private},
		{0o777, 0o600, false},
		{0o700, 0o666, false},
	} {
		//nolint:gosec // The writable modes are what is under test.
		if err := os.Chmod(dir, tc.dirMode); err != nil {
			t.Fatal(err)
		}
		//nolint:gosec // The writable modes are what is under test.
		if err := os.Chmod(file, tc.fileMode); err != nil {
			t.Fatal(err)
		}
		if err := trustedPath(file, true); (err == nil) != tc.want {
			t.Errorf("directory %o, file %o: trustedPath = %v, want trusted %v", tc.dirMode, tc.fileMode, err, tc.want)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}
