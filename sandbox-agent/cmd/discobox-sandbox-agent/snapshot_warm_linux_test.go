package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The warm checkout is made with every missing directory above it, and the
// topmost of those is what goes once the script is done, so nothing of it is
// left on the disk the image keeps. One that exists already is refused.
func TestTheWarmTargetIsMadeWithWhatGoesAfterIt(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "workspace", "widget")
	made, err := makeWarmTarget(target, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	if len(made) != 1 || made[0] != filepath.Join(root, "workspace") {
		t.Fatalf("made %v, want the new workspace directory", made)
	}
	if info, err := os.Stat(target); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("target = %v, %v, want a 0700 directory", info, err)
	}
	if _, err := makeWarmTarget(target, os.Getuid(), os.Getgid()); err == nil {
		t.Fatal("an existing target was accepted")
	}
	existing := filepath.Join(root, "workspace", "other")
	made, err = makeWarmTarget(existing, os.Getuid(), os.Getgid())
	if err != nil || len(made) != 1 || made[0] != existing {
		t.Fatalf("under an existing parent made %v, %v, want only the target", made, err)
	}
}
