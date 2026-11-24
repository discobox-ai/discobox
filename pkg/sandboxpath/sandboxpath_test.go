package sandboxpath

import (
	"testing"

	"github.com/discobox-ai/discobox/pkg/platform"
)

var (
	linux   = For(platform.Platform{OS: "linux", Arch: "amd64"})
	darwin  = For(platform.Platform{OS: "darwin", Arch: "arm64"})
	windows = For(platform.Platform{OS: "windows", Arch: "amd64"})
)

func TestWorkingRoot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths Paths
		want  string
	}{
		{"linux", linux, "/workspace"},
		{"darwin", darwin, "/workspace"},
		{"windows", windows, `C:\workspace`},
	} {
		if got := tc.paths.WorkingRoot(); got != tc.want {
			t.Errorf("%s: WorkingRoot() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestVolumesAreLinuxOnly(t *testing.T) {
	if !linux.Volumes() {
		t.Error("linux has no volumes")
	}
	if darwin.Volumes() || windows.Volumes() {
		t.Error("a non-Linux sandbox has volumes")
	}
	if For(platform.Platform{}).Volumes() {
		t.Error("an undeclared platform has volumes")
	}
}

func TestIsAbs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths Paths
		value string
		want  bool
	}{
		{"linux root", linux, "/", true},
		{"linux absolute", linux, "/home/ada/.cache", true},
		{"linux relative", linux, "home/ada", false},
		{"linux drive is relative", linux, `C:\Users\ada`, false},
		{"darwin absolute", darwin, "/Users/ada", true},
		{"darwin relative", darwin, "./src", false},
		{"windows drive", windows, `C:\Users\ada`, true},
		{"windows drive, slashes", windows, "c:/Users/ada", true},
		{"windows drive root", windows, `D:\`, true},
		{"windows share", windows, `\\server\share\src`, true},
		{"windows share, slashes", windows, "//server/share", true},
		{"windows drive-relative", windows, `C:src`, false},
		{"windows bare drive", windows, `C:`, false},
		{"windows rooted, no drive", windows, `\Users\ada`, false},
		{"windows POSIX path", windows, "/workspace", false},
		{"windows server, no share", windows, `\\server`, false},
		{"windows relative", windows, `src\app`, false},
	} {
		if got := tc.paths.IsAbs(tc.value); got != tc.want {
			t.Errorf("%s: IsAbs(%q) = %v, want %v", tc.name, tc.value, got, tc.want)
		}
	}
}

func TestClean(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths Paths
		value string
		want  string
	}{
		{"linux", linux, "/workspace//a/./b/../c/", "/workspace/a/c"},
		{"linux above root", linux, "/../x", "/x"},
		{"linux backslash is a name", linux, `/a\b`, `/a\b`},
		{"darwin", darwin, "/Users/ada/../bob/", "/Users/bob"},
		{"windows separators", windows, "C:/workspace/a//b/", `C:\workspace\a\b`},
		{"windows dots", windows, `C:\a\.\b\..\c`, `C:\a\c`},
		{"windows above drive", windows, `C:\..\..\x`, `C:\x`},
		{"windows drive root", windows, `C:/`, `C:\`},
		{"windows bare drive", windows, `C:`, `C:`},
		{"windows drive-relative", windows, `C:a\..\b`, `C:b`},
		{"windows share", windows, `\\srv\sh\a\..\..\b`, `\\srv\sh\b`},
		{"windows share alone", windows, `\\srv\sh`, `\\srv\sh\`},
		{"windows relative", windows, `a/b/../c`, `a\c`},
	} {
		if got := tc.paths.Clean(tc.value); got != tc.want {
			t.Errorf("%s: Clean(%q) = %q, want %q", tc.name, tc.value, got, tc.want)
		}
	}
}

func TestJoin(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths Paths
		elem  []string
		want  string
	}{
		{"linux", linux, []string{"/workspace", "source"}, "/workspace/source"},
		{"darwin", darwin, []string{"/workspace", "", "a/../b"}, "/workspace/b"},
		{"windows", windows, []string{`C:\workspace`, "source"}, `C:\workspace\source`},
		{"windows slashes in an element", windows, []string{`C:\workspace`, "a/b"}, `C:\workspace\a\b`},
		{"nothing", linux, []string{"", ""}, ""},
	} {
		if got := tc.paths.Join(tc.elem...); got != tc.want {
			t.Errorf("%s: Join(%q) = %q, want %q", tc.name, tc.elem, got, tc.want)
		}
	}
}

func TestDir(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths Paths
		value string
		want  string
	}{
		{"linux", linux, "/workspace/source", "/workspace"},
		{"linux root", linux, "/", "/"},
		{"darwin", darwin, "/Users/ada/src/", "/Users/ada/src"},
		{"windows", windows, `C:\workspace\source`, `C:\workspace`},
		{"windows slashes", windows, "C:/workspace/source", `C:\workspace`},
		{"windows drive root", windows, `C:\`, `C:\`},
		{"windows top level", windows, `C:\workspace`, `C:\`},
		{"windows share", windows, `\\srv\sh\src`, `\\srv\sh\`},
		{"windows relative", windows, `a\b`, `a`},
	} {
		if got := tc.paths.Dir(tc.value); got != tc.want {
			t.Errorf("%s: Dir(%q) = %q, want %q", tc.name, tc.value, got, tc.want)
		}
	}
}

func TestRooted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths Paths
		value string
		want  string
	}{
		{"linux", linux, "  /workspace/src/ ", "/workspace/src"},
		{"linux relative is read from the root", linux, "workspace/src", "/workspace/src"},
		{"linux doubled root", linux, "//workspace", "/workspace"},
		{"linux root", linux, "/", ""},
		{"linux root by dots", linux, "/a/..", ""},
		{"linux space inside is part of the name", linux, " /mnt/e/Work/Demo project/app ", "/mnt/e/Work/Demo project/app"},
		{"linux tab inside", linux, "/work\tspace", ""},
		{"linux newline inside", linux, "/work\nspace", ""},
		{"linux NUL inside", linux, "/work\x00space", ""},
		{"linux DEL inside", linux, "/work\x7fspace", ""},
		{"linux C1 control inside", linux, "/work\u0085space", ""},
		{"windows space inside is part of the name", windows, `E:\Work\Demo project\app`, `E:\Work\Demo project\app`},
		{"windows control inside", windows, "C:\\work\x01space", ""},
		{"linux blank", linux, "  ", ""},
		{"linux drive is a name under the root", linux, `C:\src`, `/C:\src`},
		{"darwin relative", darwin, "src", "/src"},
		{"darwin", darwin, "/Users/ada/src", "/Users/ada/src"},
		{"windows", windows, "c:/src/app", `c:\src\app`},
		{"windows drive root", windows, `C:\`, ""},
		{"windows share root", windows, `\\srv\sh`, ""},
		{"windows share", windows, `\\srv\sh\src`, `\\srv\sh\src`},
		{"windows POSIX path", windows, "/workspace", ""},
		{"windows drive-relative", windows, `C:src`, ""},
	} {
		if got := tc.paths.Rooted(tc.value); got != tc.want {
			t.Errorf("%s: Rooted(%q) = %q, want %q", tc.name, tc.value, got, tc.want)
		}
	}
}

func TestHomeRelative(t *testing.T) {
	for _, tc := range []struct {
		value string
		rest  string
		ok    bool
	}{
		{"~/.discobox/skill-sources/tools", ".discobox/skill-sources/tools", true},
		{"~/x", "x", true},
		{"~", "", false},
		{"~/", "", false},
		{"~/.", "", false},
		{"~/..", "", false},
		{"~/../etc", "", false},
		{"~/a/../b", "", false},
		{"~/a/", "", false},
		{"~//a", "", false},
		{`~/a\b`, "", false},
		{"~/a\nb", "", false},
		{"~user/a", "", false},
		{"/home/u/a", "", false},
		{"a", "", false},
	} {
		rest, ok := HomeRelative(tc.value)
		if rest != tc.rest || ok != tc.ok {
			t.Errorf("HomeRelative(%q) = %q, %v; want %q, %v", tc.value, rest, ok, tc.rest, tc.ok)
		}
	}
}

func TestExpandHome(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths Paths
		value string
		home  string
		want  string
	}{
		{"linux", linux, "~/.discobox/skill-sources/tools", "/home/u", "/home/u/.discobox/skill-sources/tools"},
		{"darwin", darwin, "~/x", "/Users/u", "/Users/u/x"},
		{"windows", windows, "~/.discobox/skill-sources/tools", `C:\Users\u`, `C:\Users\u\.discobox\skill-sources\tools`},
		{"absolute kept", linux, "/workspace/app", "/home/u", "/workspace/app"},
		{"invalid kept", linux, "~/../x", "/home/u", "~/../x"},
		{"no home kept", linux, "~/x", "", "~/x"},
	} {
		if got := tc.paths.ExpandHome(tc.value, tc.home); got != tc.want {
			t.Errorf("%s: ExpandHome(%q, %q) = %q, want %q", tc.name, tc.value, tc.home, got, tc.want)
		}
	}
}

func TestIsTarget(t *testing.T) {
	for _, tc := range []struct {
		paths Paths
		value string
		want  bool
	}{
		{linux, "/workspace/app", true},
		{linux, "~/.discobox/skill-sources/tools", true},
		{windows, "~/.discobox/skill-sources/tools", true},
		{windows, `C:\workspace\app`, true},
		{linux, "/workspace/app/", false},
		{linux, "workspace/app", false},
		{linux, "~/../x", false},
		{windows, "/workspace/app", false},
	} {
		if got := tc.paths.IsTarget(tc.value); got != tc.want {
			t.Errorf("%s IsTarget(%q) = %v, want %v", tc.paths.OS(), tc.value, got, tc.want)
		}
	}
}

// Containment is judged by the sandbox's platform, never the host's: the pool
// agent and the sandbox agent ask it of the same paths from different hosts,
// and path/filepath on a Windows host read "/srv/code" and "/workspace" as
// relatives of each other.
func TestWithinJudgesContainmentByTheSandboxsPlatform(t *testing.T) {
	linux := For(platform.Platform{OS: "linux"})
	windows := For(platform.Platform{OS: "windows"})
	for _, tc := range []struct {
		paths      Paths
		dir, value string
		want       bool
	}{
		{linux, "/workspace", "/workspace", true},
		{linux, "/workspace/", "/workspace", true},
		{linux, "/workspace", "/workspace/app", true},
		{linux, "/home/dev", "/home/dev/workspace", true},
		{linux, "/", "/workspace", true},
		{linux, "/srv/code", "/workspace", false},
		{linux, "/work", "/workspace", false},
		{linux, "/workspace/app", "/workspace", false},
		{windows, `C:\work`, `C:\work\app`, true},
		{windows, `C:\`, `C:\work`, true},
		{windows, `C:/work`, `C:\work\app`, true},
		{windows, `C:\work`, `C:\workspace`, false},
		{windows, `\\server\share`, `\\server\share\app`, true},
		{windows, `\\server\share`, `\\server\shared`, false},
	} {
		if got := tc.paths.Within(tc.dir, tc.value); got != tc.want {
			t.Errorf("%s Within(%q, %q) = %v, want %v", tc.paths.OS(), tc.dir, tc.value, got, tc.want)
		}
	}
}
