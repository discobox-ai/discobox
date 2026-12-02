package sourcecache

import (
	"os/exec"
	"testing"
)

func TestASubmoduleRefIsOneComponentGitAccepts(t *testing.T) {
	for path, want := range map[string]string{
		"third_party/lib":       "refs/submodules/third_party%2Flib",
		"vendor/a.b/c":          "refs/submodules/vendor%2Fa.b%2Fc",
		"lib":                   "refs/submodules/lib",
		"with space/x":          "refs/submodules/with%20space%2Fx",
		".hidden":               "refs/submodules/%2Ehidden",
		"trailing.":             "refs/submodules/trailing%2E",
		"a..b":                  "refs/submodules/a%2E%2Eb",
		"name.lock":             "refs/submodules/name%2Elock",
		"name.locked":           "refs/submodules/name.locked",
		"at@{x}":                "refs/submodules/at%40%7Bx%7D",
		"percent%2F":            "refs/submodules/percent%252F",
		"café":                  "refs/submodules/caf%C3%A9",
		"tilde~caret^colon:q?*": "refs/submodules/tilde%7Ecaret%5Ecolon%3Aq%3F%2A",
	} {
		got := SubmoduleRef(path)
		if got != want {
			t.Errorf("SubmoduleRef(%q) = %q, want %q", path, got, want)
		}
		if err := exec.CommandContext(t.Context(), "git", "check-ref-format", got).Run(); err != nil {
			t.Errorf("git check-ref-format refuses %q (for %q): %v", got, path, err)
		}
	}
}

// A nested submodule's ref is not beneath its parent's, where it could not
// exist beside it.
func TestANestedSubmodulesRefIsBesideItsParents(t *testing.T) {
	parent, nested := SubmoduleRef("lib"), SubmoduleRef("lib/inner")
	if len(nested) > len(parent) && nested[:len(parent)+1] == parent+"/" {
		t.Fatalf("SubmoduleRef(lib/inner) = %q is beneath SubmoduleRef(lib) = %q", nested, parent)
	}
}
