package installer

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestStampWritesTheReleaseAndEveryDigestAndSize(t *testing.T) {
	scripts, err := Stamp("v1.2.3", []Asset{
		{Name: "discobox-windows-amd64.exe", SHA256: digest, Size: 55_123_456},
		{Name: "discobox-linux-amd64", SHA256: strings.Repeat("f", 64), Size: 53_400_000},
	})
	if err != nil {
		t.Fatal(err)
	}

	shell := string(scripts[ShellName])
	for _, want := range []string{
		"\nrelease='v1.2.3'\n",
		"\nassets='\n" + strings.Repeat("f", 64) + " 53400000 discobox-linux-amd64\n" + digest + " 55123456 discobox-windows-amd64.exe\n'\n",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("%s lacks %q", ShellName, want)
		}
	}
	powerShell := string(scripts[PowerShellName])
	for _, want := range []string{
		"\n    $release = 'v1.2.3'\n",
		"\n    $assets = @{\n" +
			"        'discobox-linux-amd64' = @{ SHA256 = '" + strings.Repeat("f", 64) + "'; Size = 53400000 }\n" +
			"        'discobox-windows-amd64.exe' = @{ SHA256 = '" + digest + "'; Size = 55123456 }\n" +
			"    }\n",
	} {
		if !strings.Contains(powerShell, want) {
			t.Errorf("%s lacks %q", PowerShellName, want)
		}
	}

	// Nothing else moves: the stamp is the only difference from the source.
	if got, want := len(strings.Split(shell, "\n")), len(strings.Split(string(shellScript), "\n"))+3; got != want {
		t.Errorf("%s has %d lines, want %d", ShellName, got, want)
	}
}

func TestStampRefusesAnythingThatCouldEscapeItsQuotes(t *testing.T) {
	good := Asset{Name: "discobox-linux-amd64", SHA256: digest, Size: 1}
	for name, tc := range map[string]struct {
		release string
		assets  []Asset
	}{
		"release without v":    {"1.2.3", []Asset{good}},
		"release with a quote": {"v1.2.3';rm -rf ~;'", []Asset{good}},
		"no assets":            {"v1.2.3", nil},
		"asset with a quote":   {"v1.2.3", []Asset{{Name: "a'b", SHA256: digest, Size: 1}}},
		"asset with a slash":   {"v1.2.3", []Asset{{Name: "../discobox", SHA256: digest, Size: 1}}},
		"uppercase digest":     {"v1.2.3", []Asset{{Name: "discobox", SHA256: strings.ToUpper(digest), Size: 1}}},
		"short digest":         {"v1.2.3", []Asset{{Name: "discobox", SHA256: digest[:63], Size: 1}}},
		"no size":              {"v1.2.3", []Asset{{Name: "discobox", SHA256: digest}}},
		"negative size":        {"v1.2.3", []Asset{{Name: "discobox", SHA256: digest, Size: -1}}},
		"asset listed twice":   {"v1.2.3", []Asset{good, good}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Stamp(tc.release, tc.assets); err == nil {
				t.Fatal("Stamp accepted it")
			}
		})
	}
}

func TestStampNeedsEachMarkerExactlyOnce(t *testing.T) {
	if _, err := stampLines("x", []byte("a\nrelease=\nrelease=\n"), map[string]string{"release=": "release='v1'"}); err == nil {
		t.Error("a doubled marker was stamped")
	}
	if _, err := stampLines("x", []byte("a\n"), map[string]string{"release=": "release='v1'"}); err == nil {
		t.Error("a missing marker was not noticed")
	}
}

// release is one release the fake GitHub serves.
type release struct {
	tag        string
	prerelease bool
	// noInstaller is a release cut before install.sh existed.
	noInstaller bool
	// main is a main build: published in its own repository, absent from
	// the Releases API's list, and the newest one is that repository's latest.
	main bool
}

// server fakes both places a release's assets are published and the Releases
// API, laid out as the installers expect them.
type server struct {
	*httptest.Server
	files map[string]map[string][]byte

	// mirror is how the mirror answers: "" serves the file, "missing" 404s,
	// "corrupt" serves other binary bytes. github is the same for the release URL.
	mirror, github string
	// rateLimited makes the API answer as GitHub does when it is.
	rateLimited bool
	// sortedAPI serves the release list compact and with its keys sorted,
	// rather than in GitHub's own order, so prerelease comes before tag_name.
	sortedAPI bool
	// hideTag misspells one release's tag_name key, which is what a parser
	// pairing the two keys by hand cannot see past.
	hideTag string
	// apiCalls counts the requests the API has answered.
	apiCalls atomic.Int32
	// mainLatest is the main builds' repository's latest release, "" for none.
	mainLatest string
	// mainSlash ends the page latest redirects to in a slash, as a static
	// file server serving a directory does.
	mainSlash bool
	// cuts is how many more asset downloads, from any source, are cut off
	// halfway: the length of the whole file announced, half of it sent, and
	// the connection closed, as an unstable connection drops one.
	cuts atomic.Int32
	// resetFor closes every resume, a request carrying a Range, that comes
	// within this long of the last cut before any answer, as reconnects fail
	// while a connection comes back. The installers wait a second before
	// their first retry and three before their second, so two seconds fails
	// one try of theirs whatever the HTTP client retries by itself.
	resetFor time.Duration
	cutMu    sync.Mutex
	cutAt    time.Time
	// cutWrong makes a cut transfer send the first half of other bytes, as
	// a file replaced between a transfer and its resume would.
	cutWrong bool
	// noRanges ignores a Range header and sends the whole file, as a source
	// that cannot resume does.
	noRanges bool
	// ranges records the Range header of every binary download, "" for none.
	rangesMu sync.Mutex
	ranges   []string
}

func newServer(t *testing.T, releases []release) *server {
	t.Helper()
	s := &server{files: map[string]map[string][]byte{}}
	var list []githubRelease
	for _, r := range releases {
		binary := fakeBinary(t, r.tag)
		sum := sha256.Sum256(binary)
		asset := hostAsset()
		s.files[r.tag] = map[string][]byte{asset: binary}
		if r.main && s.mainLatest == "" {
			s.mainLatest = r.tag
		}
		if !r.noInstaller {
			scripts, err := Stamp(r.tag, []Asset{{Name: asset, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(binary))}})
			if err != nil {
				t.Fatal(err)
			}
			for name, script := range scripts {
				s.files[r.tag][name] = script
			}
		}
		if r.main {
			continue
		}
		list = append(list, githubRelease{
			URL:        "https://api.github.com/repos/discobox-ai/discobox/releases/1",
			Author:     map[string]any{"login": "someone", "type": "User"},
			TagName:    r.tag,
			Prerelease: r.prerelease,
			// The body mentions both keys, as release notes can; the parser
			// must not take them for this release's own.
			Body:   `Fixed "tag_name": "v9.9.9", "prerelease": false, in the notes.`,
			Assets: []map[string]any{{"name": asset, "uploader": map[string]any{"login": "someone"}}},
		})
	}
	// GitHub's own shape: its field order, indented.
	githubJSON, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	// The same list with every key sorted, which a map marshals to.
	var generic []map[string]any
	if err := json.Unmarshal(githubJSON, &generic); err != nil {
		t.Fatal(err)
	}
	sortedJSON, err := json.Marshal(generic)
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	serve := func(mode *string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, ok := s.files[r.PathValue("tag")][r.PathValue("asset")]
			if ok && r.PathValue("asset") == hostAsset() {
				s.rangesMu.Lock()
				s.ranges = append(s.ranges, r.Header.Get("Range"))
				s.rangesMu.Unlock()
			}
			switch {
			case !ok || *mode == "missing":
				http.NotFound(w, r)
			case *mode == "corrupt" && r.PathValue("asset") == hostAsset():
				_, _ = w.Write(append([]byte("not "), body...))
			case r.PathValue("asset") == hostAsset() && r.Header.Get("Range") != "" && s.resetFor > 0 && time.Since(s.lastCut()) < s.resetFor:
				if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
					_ = conn.Close()
				}
			default:
				out := w
				if r.PathValue("asset") == hostAsset() && s.cuts.Add(-1) >= 0 {
					if s.cutWrong {
						body = append(bytes.Repeat([]byte{'x'}, len(body)/2), body[len(body)/2:]...)
					}
					out = &cutWriter{ResponseWriter: w, left: -1, cut: s.markCut}
				}
				if s.noRanges {
					out.Header().Set("Content-Length", strconv.Itoa(len(body)))
					_, _ = out.Write(body)
					return
				}
				// Ranges are served, as both real sources serve them.
				http.ServeContent(out, r, "", time.Time{}, bytes.NewReader(body))
			}
		}
	}
	mux.HandleFunc("GET /mirror/{tag}/{asset}", serve(&s.mirror))
	mux.HandleFunc("GET /github/{tag}/{asset}", serve(&s.github))
	// The main builds' repository: its assets, served only for main builds,
	// and its latest release, a redirect to the newest one's page as GitHub
	// answers it.
	mux.HandleFunc("GET /main/download/{tag}/{asset}", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.PathValue("tag"), "-main.") {
			http.NotFound(w, r)
			return
		}
		serve(new(string))(w, r)
	})
	mux.HandleFunc("GET /main/latest", func(w http.ResponseWriter, r *http.Request) {
		if s.mainLatest == "" {
			// GitHub's answer for a repository with no release: its list.
			http.Redirect(w, r, "/main/releases", http.StatusFound)
			return
		}
		page := "/main/tag/" + s.mainLatest
		if s.mainSlash {
			page += "/"
		}
		http.Redirect(w, r, page, http.StatusFound)
	})
	mux.HandleFunc("GET /main/tag/{tag}/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a release page") })
	mux.HandleFunc("GET /main/releases", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "no releases") })
	mux.HandleFunc("GET /main/tag/{tag}", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a release page") })
	mux.HandleFunc("GET /api/releases", func(w http.ResponseWriter, _ *http.Request) {
		s.apiCalls.Add(1)
		if s.rateLimited {
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		body := githubJSON
		if s.sortedAPI {
			body = sortedJSON
		}
		if s.hideTag != "" {
			body = []byte(strings.Replace(string(body), `"tag_name": "`+s.hideTag+`"`, `"tag_nam": "`+s.hideTag+`"`, 1))
			body = []byte(strings.Replace(string(body), `"tag_name":"`+s.hideTag+`"`, `"tag_nam":"`+s.hideTag+`"`, 1))
		}
		_, _ = w.Write(body)
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *server) markCut() {
	s.cutMu.Lock()
	defer s.cutMu.Unlock()
	s.cutAt = time.Now()
}

func (s *server) lastCut() time.Time {
	s.cutMu.Lock()
	defer s.cutMu.Unlock()
	return s.cutAt
}

// cutWriter sends the first half of the body its response announces, whole
// file or range, then closes the connection, as an unstable connection drops a
// transfer: the client has the headers and some of the bytes, and an error.
type cutWriter struct {
	http.ResponseWriter
	// left is how many more bytes go out before the cut, -1 until the first
	// write reads the announced length.
	left int64
	// cut is called once the connection is closed.
	cut func()
}

func (c *cutWriter) Write(p []byte) (int, error) {
	if c.left < 0 {
		n, _ := strconv.ParseInt(c.Header().Get("Content-Length"), 10, 64)
		c.left = n / 2
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.ResponseWriter.Write(p)
	c.left -= int64(n)
	if err == nil && c.left == 0 {
		c.ResponseWriter.(http.Flusher).Flush()
		if conn, _, herr := http.NewResponseController(c.ResponseWriter).Hijack(); herr == nil {
			_ = conn.Close()
		}
		err = errors.New("cut")
		c.cut()
	}
	return n, err
}

// githubRelease is a release as the Releases API lists it, in GitHub's field
// order: tag_name before draft and prerelease.
type githubRelease struct {
	URL        string           `json:"url"`
	Author     map[string]any   `json:"author"`
	TagName    string           `json:"tag_name"`
	Draft      bool             `json:"draft"`
	Prerelease bool             `json:"prerelease"`
	Body       string           `json:"body"`
	Assets     []map[string]any `json:"assets"`
}

// env points an installer at this server rather than at the real release.
func (s *server) env() []string {
	return []string{
		"DISCOBOX_INSTALL_SOURCES=" + s.URL + "/mirror " + s.URL + "/github",
		"DISCOBOX_INSTALL_API=" + s.URL + "/api",
		"DISCOBOX_INSTALL_MAIN_SOURCES=" + s.URL + "/main/download",
		"DISCOBOX_INSTALL_MAIN_LATEST=" + s.URL + "/main/latest",
	}
}

// script writes one of a release's installers, or the unstamped source when
// tag is empty, to a file.
func (s *server) script(t *testing.T, tag, name string) string {
	t.Helper()
	body := map[string][]byte{ShellName: shellScript, PowerShellName: powerShellScript}[name]
	if tag != "" {
		body = s.files[tag][name]
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, body, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// hostAsset is the release asset for the machine running the test.
func hostAsset() string {
	name := "discobox-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

var (
	fakeBinariesMu sync.Mutex
	fakeBinaries   = map[string][]byte{}
	fakeBinaryDir  string
)

// fakeBinary is a discobox that reports tag as its version, built once per tag.
func fakeBinary(t *testing.T, tag string) []byte {
	t.Helper()
	fakeBinariesMu.Lock()
	defer fakeBinariesMu.Unlock()
	if binary, ok := fakeBinaries[tag]; ok {
		return binary
	}
	if fakeBinaryDir == "" {
		dir, err := os.MkdirTemp("", "fakediscobox")
		if err != nil {
			t.Fatal(err)
		}
		fakeBinaryDir = dir
	}
	out := filepath.Join(fakeBinaryDir, tag+".exe")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", out, "-ldflags", "-X main.version="+tag, "./testdata/fakediscobox")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the fake discobox: %v\n%s", err, output)
	}
	binary, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	fakeBinaries[tag] = binary
	return binary
}

func TestMain(m *testing.M) {
	code := m.Run()
	if fakeBinaryDir != "" {
		_ = os.RemoveAll(fakeBinaryDir)
	}
	os.Exit(code)
}

// The releases most tests install from, newest first, in the shape ADR 0105
// leaves them: an explicit alpha on top, then a dot release nobody has blessed
// yet, then the newest blessed one, then one from before install.sh existed.
var ladder = []release{
	// Main builds, newest first, in the repository of their own.
	{tag: "v1.2.1-main.42.gbbbbbbb", main: true},
	{tag: "v1.2.1-main.41.gaaaaaaa", main: true},
	{tag: "v1.3.0-alpha.1", prerelease: true},
	{tag: "v1.2.0", prerelease: true},
	{tag: "v1.1.0"},
	{tag: "v1.0.0", noInstaller: true},
}

// installResult is what one run of an installer did.
type installResult struct {
	output  string
	err     error
	dir     string
	version string
}

// terminalVars are what the installers read to decide how their output looks:
// whether to color it, how many colors, whether to draw block characters and
// arrows, and whether the mark fits. clean drops them, so a test names its
// whole terminal and a discobox's COLORTERM=truecolor, a developer's LC_ALL, or
// a narrow pane's COLUMNS cannot change it.
// PowerShell also turns its own ANSI rendering off when NO_COLOR merely exists,
// even empty.
var terminalVars = []string{
	"NO_COLOR", "CLICOLOR_FORCE", "FORCE_COLOR",
	"TERM", "COLORTERM", "WT_SESSION",
	"LANG", "LC_ALL", "LC_CTYPE",
	"COLUMNS",
}

// clean is the environment with nothing an installer reads, so a developer's
// own DISCOBOX_CHANNEL or terminal cannot decide a test.
func clean() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, "DISCOBOX_") && !slices.Contains(terminalVars, name) {
			env = append(env, kv)
		}
	}
	return env
}

// installedVersion is what the discobox an installer put in dir says it is.
func installedVersion(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "discobox")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	out, err := exec.CommandContext(t.Context(), path, "version", "--client").Output() //nolint:gosec // The binary this test just installed, in its own temporary directory.
	if err != nil {
		t.Fatalf("the installed discobox does not run: %v", err)
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), "discobox version ")
}

func requireShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is not the Windows installer")
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "amd64" {
		t.Skip("install.sh refuses an Intel Mac")
	}
	for _, tool := range []string{"sh", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s to run install.sh with", tool)
		}
	}
}

func runShell(t *testing.T, s *server, script string, env []string, args ...string) installResult {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "bin")
	//nolint:gosec // The installer under test, with arguments this test wrote.
	cmd := exec.CommandContext(t.Context(), "sh", append([]string{script, "--dir", dir}, args...)...)
	cmd.Env = append(append(append(clean(), s.env()...), "HOME="+t.TempDir()), env...)
	out, err := cmd.CombinedOutput()
	return installResult{output: string(out), err: err, dir: dir, version: installedVersion(t, dir)}
}

func TestShellInstallsItsOwnReleaseWithoutAskingTheAPI(t *testing.T) {
	requireShell(t)
	s := newServer(t, ladder)
	got := runShell(t, s, s.script(t, "v1.1.0", ShellName), nil)
	if got.err != nil || got.version != "v1.1.0" {
		t.Fatalf("installed %q, err %v:\n%s", got.version, got.err, got.output)
	}
	if calls := s.apiCalls.Load(); calls != 0 {
		t.Errorf("the API was asked %d times; a stamped installer with no options needs no lookup", calls)
	}
}

func TestShellVerificationDoesNotContactTheServer(t *testing.T) {
	requireShell(t)
	s := newServer(t, ladder)
	got := runShell(t, s, s.script(t, "v1.1.0", ShellName), []string{"DISCOBOX_FAKE_SERVER_UNAVAILABLE=1"})
	if got.err != nil || got.version != "v1.1.0" {
		t.Fatalf("installed %q, err %v:\n%s", got.version, got.err, got.output)
	}
}

func TestShellInstallsWithGroupWritableUmask(t *testing.T) {
	requireShell(t)
	if os.Geteuid() == 0 {
		t.Skip("the default user install requires a non-root user")
	}
	const tag = "v1.2.1-main.42.gbbbbbbb"
	s := newServer(t, ladder)
	home := t.TempDir()
	script := s.script(t, tag, ShellName)
	//nolint:gosec // Runs the test-stamped installer with a shell-local umask.
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `umask 0002; exec sh "$1"`, "sh", script)
	cmd.Env = append(append(clean(), s.env()...), "HOME="+home)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install with umask 0002: %v\n%s", err, out)
	}
	if got := installedVersion(t, filepath.Join(home, ".local", "share", "discobox", "bin")); got != tag {
		t.Fatalf("installed %q, want %q", got, tag)
	}
}

// Under umask 0002 (private user groups, the Ubuntu and Debian default) any
// program that made ~/.local/share or ~/.local/bin first left it
// group-writable. The install must still go through when that group is the
// user's own, and the script must still refuse a directory another account
// can write to (the CLI's own refusal is internal/cliinstall's to test).
func TestShellInstallsUnderExistingGroupWritableDataDir(t *testing.T) {
	requireShell(t)
	if os.Geteuid() == 0 {
		t.Skip("the default user install requires a non-root user")
	}
	const tag = "v1.2.1-main.42.gbbbbbbb"
	s := newServer(t, ladder)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(home, ".local")
	bin := filepath.Join(local, "bin")
	for _, dir := range []string{local, filepath.Join(local, "share"), bin} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		//nolint:gosec // The group-writable mode is what is under test.
		if err := os.Chmod(dir, 0o775); err != nil {
			t.Fatal(err)
		}
	}
	install := func() (string, error) {
		t.Helper()
		//nolint:gosec // Runs the test-stamped installer with a shell-local umask.
		cmd := exec.CommandContext(t.Context(), "sh", "-c", `umask 0002; exec sh "$1"`, "sh", s.script(t, tag, ShellName))
		cmd.Env = append(append(clean(), s.env()...), "HOME="+home, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// On a host whose primary group is shared, such as macOS's staff, or a
	// filesystem whose ACLs ls may not show, the install must stop instead.
	out, err := install()
	if !ownGroupWrite(t, home) {
		if err == nil || !strings.Contains(out, "is writable by another account") {
			t.Fatalf("install under a ~/.local writable by a shared group: %v\n%s", err, out)
		}
		return
	}
	if err != nil {
		t.Fatalf("install under a group-writable ~/.local/share: %v\n%s", err, out)
	}
	if got := installedVersion(t, filepath.Join(local, "share", "discobox", "bin")); got != tag {
		t.Fatalf("installed %q, want %q", got, tag)
	}
	if got := installedVersion(t, bin); got != tag {
		t.Fatalf("installed %q in the group-writable ~/.local/bin, want %q", got, tag)
	}

	//nolint:gosec // The world-writable mode is what is under test.
	if err := os.Chmod(local, 0o777); err != nil {
		t.Fatal(err)
	}
	if out, err := install(); err == nil || !strings.Contains(out, local+" is writable by another account") {
		t.Fatalf("install under a world-writable ~/.local: %v\n%s", err, out)
	}
	if err := os.Chmod(local, 0o775); err != nil {
		t.Fatal(err)
	}
}

func TestShellChannelsAndVersions(t *testing.T) {
	requireShell(t)
	s := newServer(t, ladder)
	stamped := s.script(t, "v1.1.0", ShellName)
	source := s.script(t, "", ShellName)
	for name, tc := range map[string]struct {
		script string
		env    []string
		args   []string
		want   string
	}{
		"source installs stable":              {source, nil, nil, "v1.1.0"},
		"stable":                              {stamped, nil, []string{"--channel", "stable"}, "v1.1.0"},
		"beta is the newest dot release":      {stamped, nil, []string{"--channel", "beta"}, "v1.2.0"},
		"latest is still beta":                {stamped, nil, []string{"--channel", "latest"}, "v1.2.0"},
		"edge includes an alpha":              {stamped, nil, []string{"--channel=edge"}, "v1.3.0-alpha.1"},
		"main is the newest main build":       {stamped, nil, []string{"--channel", "main"}, "v1.2.1-main.42.gbbbbbbb"},
		"main from the source":                {source, []string{"DISCOBOX_CHANNEL=main"}, nil, "v1.2.1-main.42.gbbbbbbb"},
		"a main build by version":             {stamped, nil, []string{"--version", "v1.2.1-main.41.gaaaaaaa"}, "v1.2.1-main.41.gaaaaaaa"},
		"a main build installs itself":        {s.script(t, "v1.2.1-main.41.gaaaaaaa", ShellName), nil, nil, "v1.2.1-main.41.gaaaaaaa"},
		"a version":                           {stamped, nil, []string{"--version", "v1.2.0"}, "v1.2.0"},
		"a version without its v":             {source, nil, []string{"--version", "1.3.0-alpha.1"}, "v1.3.0-alpha.1"},
		"channel from the environment":        {stamped, []string{"DISCOBOX_CHANNEL=beta"}, nil, "v1.2.0"},
		"version beats channel in env":        {stamped, []string{"DISCOBOX_CHANNEL=edge", "DISCOBOX_VERSION=v1.2.0"}, nil, "v1.2.0"},
		"a flag beats the environment":        {stamped, []string{"DISCOBOX_VERSION=v1.2.0"}, []string{"--channel", "stable"}, "v1.1.0"},
		"a version flag beats a channel flag": {stamped, nil, []string{"--channel", "edge", "--version", "v1.2.0"}, "v1.2.0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := runShell(t, s, tc.script, tc.env, tc.args...)
			if got.err != nil || got.version != tc.want {
				t.Fatalf("installed %q, want %s; err %v:\n%s", got.version, tc.want, got.err, got.output)
			}
		})
	}
}

// latest was the beta channel's name, and still installs it, saying so.
func TestShellLatestSaysItIsNowBeta(t *testing.T) {
	requireShell(t)
	s := newServer(t, ladder)
	got := runShell(t, s, s.script(t, "v1.1.0", ShellName), nil, "--channel", "latest")
	if got.err != nil || got.version != "v1.2.0" {
		t.Fatalf("installed %q, want v1.2.0; err %v:\n%s", got.version, got.err, got.output)
	}
	if !strings.Contains(got.output, "the latest channel is now called beta") {
		t.Errorf("--channel latest did not say it is now beta:\n%s", got.output)
	}
}

// Main builds are looked up in their own repository, never in the Releases
// API, and a repository with none yet says so.
func TestShellMainChannel(t *testing.T) {
	requireShell(t)
	s := newServer(t, ladder)
	got := runShell(t, s, s.script(t, "v1.1.0", ShellName), nil, "--channel", "main")
	if got.err != nil || got.version != "v1.2.1-main.42.gbbbbbbb" {
		t.Fatalf("installed %q; err %v:\n%s", got.version, got.err, got.output)
	}
	if calls := s.apiCalls.Load(); calls != 0 {
		t.Errorf("the Releases API was asked %d times for the main channel", calls)
	}

	s.mainSlash = true
	got = runShell(t, s, s.script(t, "v1.1.0", ShellName), nil, "--channel", "main")
	if got.err != nil || got.version != "v1.2.1-main.42.gbbbbbbb" {
		t.Fatalf("a release page ending in a slash: installed %q; err %v:\n%s", got.version, got.err, got.output)
	}

	empty := newServer(t, []release{{tag: "v1.1.0"}})
	got = runShell(t, empty, empty.script(t, "v1.1.0", ShellName), nil, "--channel", "main")
	if got.err == nil || !strings.Contains(got.output, "no build on the main channel yet") {
		t.Fatalf("an empty main channel: installed %q, err %v:\n%s", got.version, got.err, got.output)
	}
}

func TestShellReadsTheReleaseListWhateverItsKeyOrder(t *testing.T) {
	requireShell(t)
	s := newServer(t, ladder)
	s.sortedAPI = true
	for channel, want := range map[string]string{"stable": "v1.1.0", "beta": "v1.2.0", "edge": "v1.3.0-alpha.1"} {
		got := runShell(t, s, s.script(t, "", ShellName), nil, "--channel", channel)
		if got.err != nil || got.version != want {
			t.Errorf("%s: installed %q, want %s; err %v:\n%s", channel, got.version, want, got.err, got.output)
		}
	}
}

func TestShellEdgeIsStableWhenStableIsNewest(t *testing.T) {
	requireShell(t)
	// Every release blessed but an old rc: the mirror's prerelease alias now
	// points backwards, and edge must not follow it.
	s := newServer(t, []release{{tag: "v2.0.0"}, {tag: "v1.9.0-rc.1", prerelease: true}})
	got := runShell(t, s, s.script(t, "v2.0.0", ShellName), nil, "--channel", "edge")
	if got.err != nil || got.version != "v2.0.0" {
		t.Fatalf("installed %q, want v2.0.0; err %v:\n%s", got.version, got.err, got.output)
	}
}

func TestShellFallsBackFromTheMirror(t *testing.T) {
	requireShell(t)
	for _, mode := range []string{"missing", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			s := newServer(t, ladder)
			s.mirror = mode
			got := runShell(t, s, s.script(t, "v1.1.0", ShellName), nil, "--channel", "beta")
			if got.err != nil || got.version != "v1.2.0" {
				t.Fatalf("installed %q, err %v:\n%s", got.version, got.err, got.output)
			}
		})
	}
}

func TestShellRefuses(t *testing.T) {
	requireShell(t)
	for name, tc := range map[string]struct {
		mirror, github string
		rateLimited    bool
		args           []string
		want           string
	}{
		"bytes that match no digest":  {mirror: "corrupt", github: "corrupt", want: "SHA-256"},
		"a release with no installer": {args: []string{"--version", "v1.0.0"}, want: "v1.0.0 has no installer"},
		"a rate-limited lookup":       {rateLimited: true, args: []string{"--channel", "edge"}, want: "rate limiting"},
		"an unknown channel":          {args: []string{"--channel", "nightly"}, want: "no channel called nightly"},
		"a deleted main build":        {args: []string{"--version", "v1.2.1-main.7.gccccccc"}, want: "--channel main"},
		"an unknown option":           {args: []string{"--force"}, want: "unknown option --force"},
		"a version that is not one":   {args: []string{"--version", "main"}, want: "not a release version"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newServer(t, ladder)
			s.mirror, s.github, s.rateLimited = tc.mirror, tc.github, tc.rateLimited
			got := runShell(t, s, s.script(t, "v1.1.0", ShellName), nil, tc.args...)
			if got.err == nil {
				t.Fatalf("installed %q:\n%s", got.version, got.output)
			}
			if !strings.Contains(got.output, tc.want) {
				t.Errorf("output does not say %q:\n%s", tc.want, got.output)
			}
			if got.version != "" {
				t.Errorf("installed %s anyway", got.version)
			}
		})
	}
}

// powerShells are the PowerShells on this machine: pwsh wherever it is found,
// and Windows PowerShell 5.1 too on Windows, which is what `irm | iex` most
// often runs under there.
func powerShells(t *testing.T) []string {
	t.Helper()
	if runtime.GOOS == "darwin" && runtime.GOARCH == "amd64" {
		t.Skip("install.ps1 refuses an Intel Mac")
	}
	found := findPowerShells()
	if len(found) == 0 {
		t.Skip("no PowerShell to run install.ps1 with")
	}
	return found
}

// findPowerShells lists the PowerShells install.ps1 can run under here, none
// on an Intel Mac, which it refuses.
func findPowerShells() []string {
	if runtime.GOOS == "darwin" && runtime.GOARCH == "amd64" {
		return nil
	}
	var found []string
	names := []string{"pwsh"}
	if runtime.GOOS == "windows" {
		names = append(names, "powershell")
	}
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil {
			found = append(found, path)
		}
	}
	return found
}

// psQuote is a PowerShell single-quoted string.
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// runPowerShell runs install.ps1 the two ways people do: as a script block
// given parameters, or piped to Invoke-Expression and configured through the
// environment, which is the only way `irm | iex` takes options.
func runPowerShell(t *testing.T, shell string, s *server, script string, iex bool, env []string, params string) installResult {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "bin")
	var command string
	if iex {
		env = append(env, "DISCOBOX_INSTALL_DIR="+dir, "DISCOBOX_NO_MODIFY_PATH=1")
		command = fmt.Sprintf("Get-Content -Raw -LiteralPath %s | Invoke-Expression", psQuote(script))
	} else {
		command = fmt.Sprintf("& ([scriptblock]::Create((Get-Content -Raw -LiteralPath %s))) -InstallDir %s -NoModifyPath %s",
			psQuote(script), psQuote(dir), params)
	}
	//nolint:gosec // A PowerShell this test found on PATH, running the installer under test.
	cmd := exec.CommandContext(t.Context(), shell, "-NoProfile", "-NonInteractive", "-Command", command)
	cmd.Env = append(append(append(clean(), s.env()...), "HOME="+t.TempDir()), env...)
	out, err := cmd.CombinedOutput()
	return installResult{output: string(out), err: err, dir: dir, version: installedVersion(t, dir)}
}

func TestPowerShell(t *testing.T) {
	for _, shell := range powerShells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			s := newServer(t, ladder)
			stamped := s.script(t, "v1.1.0", PowerShellName)
			for name, tc := range map[string]struct {
				iex    bool
				env    []string
				params string
				want   string
			}{
				"its own release":                   {false, nil, "", "v1.1.0"},
				"server unavailable":                {false, []string{"DISCOBOX_FAKE_SERVER_UNAVAILABLE=1"}, "", "v1.1.0"},
				"its own release through iex":       {true, nil, "", "v1.1.0"},
				"edge":                              {false, nil, "-Channel edge", "v1.3.0-alpha.1"},
				"beta through iex":                  {true, []string{"DISCOBOX_CHANNEL=beta"}, "", "v1.2.0"},
				"latest is still beta":              {false, nil, "-Channel latest", "v1.2.0"},
				"main":                              {false, nil, "-Channel main", "v1.2.1-main.42.gbbbbbbb"},
				"a main build by version":           {false, nil, "-Version v1.2.1-main.41.gaaaaaaa", "v1.2.1-main.41.gaaaaaaa"},
				"a version":                         {false, nil, "-Version 1.2.0", "v1.2.0"},
				"a parameter beats the environment": {false, []string{"DISCOBOX_VERSION=v1.2.0"}, "-Channel stable", "v1.1.0"},
			} {
				t.Run(name, func(t *testing.T) {
					got := runPowerShell(t, shell, s, stamped, tc.iex, tc.env, tc.params)
					if got.err != nil || got.version != tc.want {
						t.Fatalf("installed %q, want %s; err %v:\n%s", got.version, tc.want, got.err, got.output)
					}
				})
			}
		})
	}
}

func TestPowerShellFallsBackAndRefuses(t *testing.T) {
	for _, shell := range powerShells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			s := newServer(t, ladder)
			s.mirror = "corrupt"
			got := runPowerShell(t, shell, s, s.script(t, "v1.1.0", PowerShellName), false, nil, "")
			if got.err != nil || got.version != "v1.1.0" {
				t.Fatalf("a corrupt mirror did not fall back: installed %q, err %v:\n%s", got.version, got.err, got.output)
			}

			s.github = "corrupt"
			got = runPowerShell(t, shell, s, s.script(t, "v1.1.0", PowerShellName), false, nil, "")
			if got.err == nil || !strings.Contains(got.output, "SHA-256") {
				t.Fatalf("installed %q from bytes that match no digest:\n%s", got.version, got.output)
			}

			s.mirror, s.github, s.rateLimited = "", "", true
			got = runPowerShell(t, shell, s, s.script(t, "v1.1.0", PowerShellName), false, nil, "-Channel beta")
			if got.err == nil || !strings.Contains(got.output, "rate limiting") {
				t.Fatalf("a rate-limited lookup did not say so: err %v:\n%s", got.err, got.output)
			}

			s.rateLimited = false
			got = runPowerShell(t, shell, s, s.script(t, "v1.1.0", PowerShellName), false, nil, "-Version v1.0.0")
			if got.err == nil || !strings.Contains(got.output, "v1.0.0 has no installer") {
				t.Fatalf("a release with no installer did not say so: err %v:\n%s", got.err, got.output)
			}

			got = runPowerShell(t, shell, s, s.script(t, "v1.1.0", PowerShellName), false, nil, "-Version v1.2.1-main.7.gccccccc")
			if got.err == nil || !strings.Contains(got.output, "-Channel main") {
				t.Fatalf("a deleted main build did not say to install the newest: err %v:\n%s", got.err, got.output)
			}

			empty := newServer(t, []release{{tag: "v1.1.0"}})
			got = runPowerShell(t, shell, empty, empty.script(t, "v1.1.0", PowerShellName), false, nil, "-Channel main")
			if got.err == nil || !strings.Contains(got.output, "no build on the main channel yet") {
				t.Fatalf("an empty main channel did not say so: err %v:\n%s", got.err, got.output)
			}
		})
	}
}

// styleEnv is a terminal that can show everything: the mark, its colors, and
// the symbols. CLICOLOR_FORCE stands in for the terminal a test does not have.
var styleEnv = []string{"CLICOLOR_FORCE=1", "COLORTERM=truecolor", "TERM=xterm-256color", "LANG=C.UTF-8"}

const (
	// The lit side of the mark, which is also the color the console frames its
	// window in (cli/internal/tui/theme.go).
	markPurple = "\x1b[38;2;244;92;255m"
	// The shadow side, which appears in the mark and nowhere else, so it is
	// what says the mark itself was drawn.
	shadowPurple = "\x1b[38;2;139;47;214m"
)

func TestShellDrawsTheMarkOnlyWhereItShows(t *testing.T) {
	requireShell(t)
	s := newServer(t, ladder)
	script := s.script(t, "v1.1.0", ShellName)

	// The sentence is the same either way: nothing here reads only in color.
	plain := runShell(t, s, script, nil)
	if strings.Contains(plain.output, "\x1b[") {
		t.Errorf("a pipe got escape sequences:\n%q", plain.output)
	}
	if !strings.Contains(plain.output, "installed discobox v1.1.0 to") {
		t.Errorf("plain output lost its sentence:\n%s", plain.output)
	}

	styled := runShell(t, s, script, styleEnv)
	for _, want := range []string{shadowPurple, markPurple, "\u2713", "\u2192"} {
		if !strings.Contains(styled.output, want) {
			t.Errorf("a terminal that shows everything did not get %q:\n%q", want, styled.output)
		}
	}
	if !strings.Contains(styled.output, "installed discobox v1.1.0 to") {
		t.Errorf("styled output lost its sentence:\n%s", styled.output)
	}

	// NO_COLOR wins over being asked for color, per no-color.org.
	none := runShell(t, s, script, append(append([]string{}, styleEnv...), "NO_COLOR=1"))
	if strings.Contains(none.output, "\x1b[") {
		t.Errorf("NO_COLOR got escape sequences:\n%q", none.output)
	}

	// Sixteen colors is not enough for the mark, which is shading rather than
	// line art — the rule the console's newLogo applies. The messages keep theirs.
	sixteen := runShell(t, s, script, []string{"CLICOLOR_FORCE=1", "TERM=xterm", "LANG=C.UTF-8"})
	if strings.Contains(sixteen.output, shadowPurple) || strings.Contains(sixteen.output, markPurple) {
		t.Errorf("a 16-color terminal was sent the mark:\n%q", sixteen.output)
	}
	if !strings.Contains(sixteen.output, "\x1b[") {
		t.Errorf("a 16-color terminal got no color at all:\n%q", sixteen.output)
	}

	// A terminal that is not being told to expect UTF-8 gets no block
	// characters and no arrows.
	ascii := runShell(t, s, script, []string{"CLICOLOR_FORCE=1", "COLORTERM=truecolor", "TERM=xterm-256color", "LANG=C", "LC_ALL=C"})
	if strings.Contains(ascii.output, shadowPurple) || strings.Contains(ascii.output, "\u2713") {
		t.Errorf("a non-UTF-8 terminal got the mark or its symbols:\n%q", ascii.output)
	}
}

func TestShellStyleCasesIgnoreTheCallersTerminal(t *testing.T) {
	requireShell(t)
	t.Setenv("NO_COLOR", "")
	// What a discobox's own shell, or a developer's, hands the test process.
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("LC_ALL", "C")
	t.Setenv("COLUMNS", "20")
	s := newServer(t, ladder)
	script := s.script(t, "v1.1.0", ShellName)

	styled := runShell(t, s, script, styleEnv)
	if !strings.Contains(styled.output, "→") {
		t.Errorf("a UTF-8 terminal got no arrows; the caller's LC_ALL leaked in:\n%q", styled.output)
	}
	if !strings.Contains(styled.output, shadowPurple) {
		t.Errorf("a terminal that shows everything got no mark; the caller's COLUMNS leaked in:\n%q", styled.output)
	}
	sixteen := runShell(t, s, script, []string{"CLICOLOR_FORCE=1", "TERM=xterm", "LANG=C.UTF-8"})
	if strings.Contains(sixteen.output, markPurple) {
		t.Errorf("a 16-color terminal was sent the mark; the caller's COLORTERM leaked in:\n%q", sixteen.output)
	}
}

func TestPowerShellDrawsTheMarkOnlyWhereItShows(t *testing.T) {
	for _, shell := range powerShells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			s := newServer(t, ladder)
			script := s.script(t, "v1.1.0", PowerShellName)

			plain := runPowerShell(t, shell, s, script, false, nil, "")
			if strings.Contains(plain.output, "\x1b[") {
				t.Errorf("a captured stream got escape sequences:\n%q", plain.output)
			}
			if !strings.Contains(plain.output, "installed discobox v1.1.0 to") {
				t.Errorf("plain output lost its sentence:\n%s", plain.output)
			}

			styled := runPowerShell(t, shell, s, script, false, styleEnv, "")
			for _, want := range []string{shadowPurple, markPurple, "\u2713"} {
				if !strings.Contains(styled.output, want) {
					t.Errorf("a terminal that shows everything did not get %q:\n%q", want, styled.output)
				}
			}

			none := runPowerShell(t, shell, s, script, false, append(append([]string{}, styleEnv...), "NO_COLOR=1"), "")
			if strings.Contains(none.output, "\x1b[") {
				t.Errorf("NO_COLOR got escape sequences:\n%q", none.output)
			}
		})
	}
}

// TestScriptsAreASCII guards the rule install.ps1 depends on: Windows
// PowerShell 5.1 reads a file with no byte order mark in the ANSI code page, so
// one em dash in a comment — the punctuation the rest of this repository is
// written with — makes the script unreadable to half of its Windows users.
// Nothing else would notice until a release shipped it.
func TestScriptsAreASCII(t *testing.T) {
	for name, script := range map[string][]byte{ShellName: shellScript, PowerShellName: powerShellScript} {
		line := 1
		for i, b := range script {
			switch {
			case b == '\n':
				line++
			case b == '\r':
				t.Errorf("%s:%d: a carriage return at byte %d", name, line, i)
			case b > 0x7f:
				t.Errorf("%s:%d: a non-ASCII byte %#x at byte %d", name, line, b, i)
			}
		}
	}
}

func TestShellRefusesAReleaseListItCannotRead(t *testing.T) {
	requireShell(t)
	// Pairing tag_name with prerelease by hand cannot see a release boundary,
	// so a key it misses would pair this release's flag with the next one's
	// tag and misreport every release after it — an alpha installed as stable.
	s := newServer(t, ladder)
	s.hideTag = "v1.2.0"
	got := runShell(t, s, s.script(t, "v1.1.0", ShellName), nil, "--channel", "stable")
	if got.err == nil {
		t.Fatalf("installed %q from a release list it could not read:\n%s", got.version, got.output)
	}
	if !strings.Contains(got.output, "could not read the release list") {
		t.Errorf("output does not say the list was unreadable:\n%s", got.output)
	}
}

func TestShellStagesTheServerOnlyWhenAsked(t *testing.T) {
	requireShell(t)
	s := newServer(t, ladder)
	script := s.script(t, "v1.1.0", ShellName)

	// Without --stage the server is left for first use, and the installer says
	// where it comes from, as the Homebrew formula's caveats do.
	quiet := runShell(t, s, script, nil)
	if quiet.err != nil {
		t.Fatalf("err %v:\n%s", quiet.err, quiet.output)
	}
	if strings.Contains(quiet.output, "staged the server") {
		t.Errorf("the server was staged without being asked for:\n%s", quiet.output)
	}
	if !strings.Contains(quiet.output, "admin server stage") {
		t.Errorf("output does not say how to stage the server:\n%s", quiet.output)
	}

	staged := runShell(t, s, script, nil, "--stage")
	if staged.err != nil || !strings.Contains(staged.output, "staged the server for v1.1.0") {
		t.Fatalf("--stage did not stage: err %v:\n%s", staged.err, staged.output)
	}

	// It reaches the installer a hand-over runs, like --dir does.
	delegated := runShell(t, s, script, nil, "--version", "v1.2.0", "--stage")
	if delegated.err != nil || !strings.Contains(delegated.output, "staged the server for v1.2.0") {
		t.Fatalf("--stage did not survive the hand-over: err %v:\n%s", delegated.err, delegated.output)
	}

	// A failed stage is a failed run — it was what was asked for — but it says
	// the CLI is installed, because it is.
	failed := runShell(t, s, script, []string{"DISCOBOX_FAKE_STAGE_FAILS=1"}, "--stage")
	if failed.err == nil {
		t.Fatalf("a failed stage passed:\n%s", failed.output)
	}
	if failed.version != "v1.1.0" {
		t.Errorf("the CLI is not installed after a failed stage: %q", failed.version)
	}
	if !strings.Contains(failed.output, "is installed at") {
		t.Errorf("a failed stage does not say the CLI installed:\n%s", failed.output)
	}
}

func TestPowerShellStagesTheServerOnlyWhenAsked(t *testing.T) {
	for _, shell := range powerShells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			s := newServer(t, ladder)
			script := s.script(t, "v1.1.0", PowerShellName)

			quiet := runPowerShell(t, shell, s, script, false, nil, "")
			if quiet.err != nil {
				t.Fatalf("err %v:\n%s", quiet.err, quiet.output)
			}
			if strings.Contains(quiet.output, "staged the server") {
				t.Errorf("the server was staged without being asked for:\n%s", quiet.output)
			}
			if !strings.Contains(quiet.output, "admin server stage") {
				t.Errorf("output does not say how to stage the server:\n%s", quiet.output)
			}

			staged := runPowerShell(t, shell, s, script, false, nil, "-Stage")
			if staged.err != nil || !strings.Contains(staged.output, "staged the server for v1.1.0") {
				t.Fatalf("-Stage did not stage: err %v:\n%s", staged.err, staged.output)
			}

			failed := runPowerShell(t, shell, s, script, false, []string{"DISCOBOX_FAKE_STAGE_FAILS=1"}, "-Stage")
			if failed.err == nil {
				t.Fatalf("a failed stage passed:\n%s", failed.output)
			}
			if failed.version != "v1.1.0" {
				t.Errorf("the CLI is not installed after a failed stage: %q", failed.version)
			}
		})
	}
}

func TestPowerShellRefusesAReleaseListItCannotRead(t *testing.T) {
	for _, shell := range powerShells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			s := newServer(t, ladder)
			s.hideTag = "v1.2.0"
			got := runPowerShell(t, shell, s, s.script(t, "v1.1.0", PowerShellName), false, nil, "-Channel stable")
			if got.err == nil {
				t.Fatalf("installed %q from a release list it could not read:\n%s", got.version, got.output)
			}
			if !strings.Contains(got.output, "could not read the release list") {
				t.Errorf("output does not say the list was unreadable:\n%s", got.output)
			}
		})
	}
}

// downloadSize is how an installer is expected to name a download's size before
// it starts: a slow download that says nothing looks frozen.
var downloadSize = regexp.MustCompile(`downloading discobox v1\.1\.0 for [a-z0-9]+/[a-z0-9]+ \([0-9]+(\.[0-9])? MB\)`)

func TestShellSaysHowBigTheDownloadIs(t *testing.T) {
	requireShell(t)
	s := newServer(t, ladder)
	script := s.script(t, "v1.1.0", ShellName)
	for name, env := range map[string][]string{"plain": nil, "styled": styleEnv} {
		got := runShell(t, s, script, env)
		if got.err != nil || got.version != "v1.1.0" {
			t.Fatalf("%s: installed %q, err %v:\n%s", name, got.version, got.err, got.output)
		}
		if !downloadSize.MatchString(got.output) {
			t.Errorf("%s: the download step does not say how big the download is:\n%s", name, got.output)
		}
	}
}

func TestPowerShellSaysHowBigTheDownloadIs(t *testing.T) {
	for _, shell := range powerShells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			s := newServer(t, ladder)
			got := runPowerShell(t, shell, s, s.script(t, "v1.1.0", PowerShellName), false, nil, "")
			if got.err != nil || got.version != "v1.1.0" {
				t.Fatalf("installed %q, err %v:\n%s", got.version, got.err, got.output)
			}
			if !downloadSize.MatchString(got.output) {
				t.Errorf("the download step does not say how big the download is:\n%s", got.output)
			}
		})
	}
}

// A download the connection drops partway through is retried, from where it
// stopped, rather than ending the install: the mirror dropping the transfer
// twice, the second time a resume of it, must not be the end of it, and the
// file is finished by a resume rather than fetched again from the start. The
// mirror alone, so falling back to the next source cannot pass for resuming.
func TestInstallersRetryADroppedDownload(t *testing.T) {
	for name, install := range bothInstallers(t) {
		t.Run(name, func(t *testing.T) {
			s := newServer(t, ladder)
			s.cuts.Store(2)
			s.github = "missing"
			got := install(t, s)
			s.rangesMu.Lock()
			ranges := s.ranges
			s.rangesMu.Unlock()
			if got.err != nil || got.version != "v1.1.0" {
				t.Fatalf("two dropped downloads ended the install: installed %q, err %v, requests' ranges %q:\n%s",
					got.version, got.err, ranges, got.output)
			}
			if len(ranges) != 3 || ranges[0] != "" || !isResume(ranges[1]) || !isResume(ranges[2]) || ranges[1] == ranges[2] {
				t.Fatalf("the retries did not each resume where the last one stopped: requests' ranges %q", ranges)
			}
		})
	}
}

// A resume that goes wrong does not end the install or move on from a source
// that has already sent part of the file: a source that ignores the range, and
// resumed bytes that miss the digest because the half already downloaded was
// of something else, start over from nothing; a resume that cannot connect is
// tried again.
func TestInstallersRecoverFromAResumeThatGoesWrong(t *testing.T) {
	for name, install := range bothInstallers(t) {
		for _, tc := range []struct {
			name  string
			setup func(s *server)
		}{
			{"the source ignores the range", func(s *server) { s.noRanges = true }},
			{"the resumed bytes miss the digest", func(s *server) { s.cutWrong = true }},
			// A source that has sent part of the file is not given up on
			// because a resume of it could not connect.
			{"a resume cannot connect", func(s *server) { s.resetFor = 2 * time.Second }},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				s := newServer(t, ladder)
				s.cuts.Store(1)
				// The mirror alone, so falling back to the next source
				// cannot pass for starting over.
				s.github = "missing"
				tc.setup(s)
				got := install(t, s)
				if got.err != nil || got.version != "v1.1.0" {
					t.Fatalf("installed %q, err %v:\n%s", got.version, got.err, got.output)
				}
			})
		}
	}
}

// A mirror that cannot be reached at all is no transfer to resume: the next
// source is tried at once, with no retry and no warning, rather than after
// five tries of a source that never answered.
func TestInstallersMoveOnFromASourceTheyCannotReach(t *testing.T) {
	closed, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := "http://" + closed.Addr().String() + "/mirror"
	_ = closed.Close()
	for name, install := range bothInstallers(t) {
		t.Run(name, func(t *testing.T) {
			s := newServer(t, ladder)
			got := install(t, s, "DISCOBOX_INSTALL_SOURCES="+unreachable+" "+s.URL+"/github")
			if got.err != nil || got.version != "v1.1.0" {
				t.Fatalf("installed %q, err %v:\n%s", got.version, got.err, got.output)
			}
			if strings.Contains(got.output, "the download from") {
				t.Fatalf("a source that never answered was tried again:\n%s", got.output)
			}
		})
	}
}

// isResume says whether a Range header asks for the rest of a file from
// somewhere past its start.
func isResume(r string) bool {
	return strings.HasPrefix(r, "bytes=") && !strings.HasPrefix(r, "bytes=0-")
}

// bothInstallers runs the v1.1.0 installer in each language this machine can
// run, keyed by name, with env added to the fake's: one missing does not skip
// the other.
func bothInstallers(t *testing.T) map[string]func(t *testing.T, s *server, env ...string) installResult {
	t.Helper()
	run := map[string]func(t *testing.T, s *server, env ...string) installResult{}
	if _, err := exec.LookPath("curl"); err == nil && runtime.GOOS != "windows" {
		run["install.sh"] = func(t *testing.T, s *server, env ...string) installResult {
			return runShell(t, s, s.script(t, "v1.1.0", ShellName), env)
		}
	}
	for _, shell := range findPowerShells() {
		run[filepath.Base(shell)+"/install.ps1"] = func(t *testing.T, s *server, env ...string) installResult {
			return runPowerShell(t, shell, s, s.script(t, "v1.1.0", PowerShellName), false, env, "")
		}
	}
	if len(run) == 0 {
		t.Skip("neither sh with curl nor a PowerShell to run an installer with")
	}
	return run
}

func TestShellManagedInstallation(t *testing.T) {
	requireShell(t)
	if os.Geteuid() == 0 {
		t.Skip("the default user install requires a non-root user")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(home, ".local", "bin")
	root := filepath.Join(home, ".local", "share", "discobox")
	active := filepath.Join(root, "bin", "discobox")
	tags := []string{"v1.1.0", "v1.2.0", "v1.3.0", "v1.4.0"}
	var releases []release
	for _, tag := range tags {
		releases = append(releases, release{tag: tag})
	}
	s := newServer(t, releases)
	run := func(tag, path string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "sh", s.script(t, tag, ShellName)) //nolint:gosec // Runs the test-stamped script.
		cmd.Env = append(append(clean(), s.env()...), "HOME="+home, "SHELL=/bin/bash", "PATH="+path)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install %s: %v\n%s", tag, err, out)
		}
		return string(out)
	}
	path := os.Getenv("PATH")
	out := run(tags[0], path)
	if _, err := os.Lstat(local); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the default bin directory was created: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".bashrc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("noninteractive install edited the shell profile: %v", err)
	}
	if !strings.Contains(out, "export PATH=") || !strings.Contains(out, active) {
		t.Fatalf("missing manual PATH and command instructions:\n%s", out)
	}

	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(local, "discobox")
	if err := os.WriteFile(legacy, fakeBinary(t, tags[0]), 0o755); err != nil {
		t.Fatal(err)
	}
	failed := exec.CommandContext(t.Context(), "sh", s.script(t, tags[1], ShellName)) //nolint:gosec // Runs the test-stamped script.
	failed.Env = append(append(clean(), s.env()...), "HOME="+home, "PATH="+local+":"+path, "DISCOBOX_FAKE_VERSION_FAILS=1")
	if out, err := failed.CombinedOutput(); err == nil || !strings.Contains(string(out), "could not run") {
		t.Fatalf("validation failure: %v\n%s", err, out)
	}
	if target, err := os.Readlink(active); err != nil || target != "../versions/"+tags[0]+"/discobox" {
		t.Fatalf("validation failure changed the active command to %q: %v", target, err)
	}
	if info, err := os.Lstat(legacy); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("validation failure changed the legacy executable: %v", err)
	}
	path = local + string(os.PathListSeparator) + path
	// Start the old binary through the command being migrated. It remains
	// runnable as that version after activation and eventual pruning.
	running := exec.CommandContext(t.Context(), legacy, "wait") //nolint:gosec // Executes the test-built CLI.
	in, err := running.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	stdout, err := running.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	output := bufio.NewScanner(stdout)
	if !output.Scan() || output.Text() != tags[0] {
		t.Fatal("the old release did not start")
	}
	for _, tag := range tags[1:] {
		run(tag, path)
	}
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	if !output.Scan() || output.Text() != tags[0] {
		t.Fatal("the old release stopped during upgrades")
	}
	if err := running.Wait(); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(legacy); err != nil || target != active {
		t.Fatalf("external link = %q, %v, want %s", target, err, active)
	}
	if got := installedVersion(t, local); got != tags[3] {
		t.Fatalf("active version = %q, want %s", got, tags[3])
	}
	if _, err := os.Stat(filepath.Join(root, "versions", tags[0])); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old version was not pruned: %v", err)
	}
	run(tags[1], path)
	run(tags[1], path)
	for _, tag := range tags[1:] {
		if got := installedVersion(t, filepath.Join(root, "versions", tag)); got != tag {
			t.Fatalf("retained %s as %q", tag, got)
		}
	}
	if got := installedVersion(t, local); got != tags[1] {
		t.Fatalf("downgraded version = %q, want %s", got, tags[1])
	}
}

func TestShellPATHConsentInATerminal(t *testing.T) {
	requireShell(t)
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires Linux script(1) and a non-root user")
	}
	tty, err := exec.LookPath("script")
	if err != nil {
		t.Skip(err)
	}
	s := newServer(t, ladder)
	stamped := s.script(t, "v1.1.0", ShellName)
	home := t.TempDir()
	env := append(append(clean(), s.env()...), "HOME="+home, "SHELL=/bin/bash", "INSTALL_FIXTURE="+stamped)
	bashrc := filepath.Join(home, ".bashrc")
	const original = "# existing profile with no final newline"
	if err := os.WriteFile(bashrc, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	for _, answer := range []string{"n", "y", "yes"} {
		// script's terminal provides stdin to the prompted helper. The
		// installer script itself comes from a separate command pipeline.
		cmd := exec.CommandContext(t.Context(), tty, "-qefc", `cat "$INSTALL_FIXTURE" | sh`, "/dev/null") //nolint:gosec // Runs the test-stamped script.
		cmd.Env = env
		cmd.Stdin = strings.NewReader(answer + "\n")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "Add ") || !strings.Contains(string(out), "[y/N]") {
			t.Fatalf("terminal install (%s): %v\n%s", answer, err, out)
		}
		got, err := os.ReadFile(bashrc)
		if err != nil {
			t.Fatal(err)
		}
		if answer == "n" && string(got) != original {
			t.Fatalf("decline changed .bashrc to %q", got)
		}
		if answer != "n" && strings.Count(string(got), "# >>> discobox >>>") != 1 {
			t.Fatalf("expected a single profile block, got %q", got)
		}
	}
	for _, init := range []string{".bashrc", ".profile"} {
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", `. "$HOME/$1"; discobox version --client`, "bash", init)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "v1.1.0") {
			t.Fatalf("%s startup: %v\n%s", init, err, out)
		}
	}
}

func TestShellOccupiedVersionDoesNotBlockLaterInstall(t *testing.T) {
	requireShell(t)
	if os.Geteuid() == 0 {
		t.Skip("requires a non-root user")
	}
	s := newServer(t, ladder)
	home := t.TempDir()
	root := filepath.Join(home, ".local", "share", "discobox")
	occupied := filepath.Join(root, "versions", "v1.1.0", "discobox")
	if err := os.MkdirAll(filepath.Dir(occupied), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(occupied, []byte("other file"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"v1.1.0", "v1.2.0"} {
		cmd := exec.CommandContext(t.Context(), "sh", s.script(t, tag, ShellName)) //nolint:gosec // Runs the test-stamped script.
		cmd.Env = append(append(clean(), s.env()...), "HOME="+home)
		out, err := cmd.CombinedOutput()
		if tag == "v1.1.0" && (err == nil || !strings.Contains(string(out), "different SHA-256 digest")) {
			t.Fatalf("occupied release: %v\n%s", err, out)
		}
		if tag == "v1.2.0" && err != nil {
			t.Fatalf("install after an occupied release: %v\n%s", err, out)
		}
	}
	if got, err := os.ReadFile(occupied); err != nil || string(got) != "other file" {
		t.Fatalf("occupied release changed to %q: %v", got, err)
	}
}

func TestPowerShellUnixHandoffUsesHostLibraries(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("checks the Linux library environment")
	}
	for _, shell := range powerShells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			bin := t.TempDir()
			sh := filepath.Join(bin, "sh")
			const guard = `#!/bin/sh
if [ "${LD_LIBRARY_PATH+x}" ]; then
    echo "PowerShell's library path reached the host shell" >&2
    exit 1
fi
exec /bin/sh "$@"
`
			if err := os.WriteFile(sh, []byte(guard), 0o755); err != nil {
				t.Fatal(err)
			}
			s := newServer(t, ladder)
			got := runPowerShell(t, shell, s, s.script(t, "v1.1.0", PowerShellName),
				false, []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "LD_LIBRARY_PATH=" + bin}, "")
			if got.err != nil || got.version != "v1.1.0" {
				t.Fatalf("PowerShell handoff: installed %q, err %v:\n%s", got.version, got.err, got.output)
			}
		})
	}
}

// An Application Control block cannot happen off Windows, so this lifts
// install.ps1's message for one out of the script and calls it with the
// exception PowerShell raises, the policy state and the signature stubbed: it
// is what decides whether turning Smart App Control off is the advice.
func TestPowerShellSaysWhatBlockedTheBinary(t *testing.T) {
	const prelude = `
$ast = [System.Management.Automation.Language.Parser]::ParseInput($env:SCRIPT, [ref]$null, [ref]$null)
$fn = $ast.Find({ param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq 'Get-DiscoboxBlockedMessage' }, $true)
. ([scriptblock]::Create($fn.Extent.Text))
$release = 'v1.2.3'
function Get-ItemProperty {
    if ($env:SAC -ne 'on') { throw 'no such key' }
    [pscustomobject]@{ VerifiedAndReputablePolicyState = 1 }
}
function Get-AuthenticodeSignature { [pscustomobject]@{ Status = $env:SIGNATURE } }
$inner = if ($env:CODE) { [ComponentModel.Win32Exception]::new([int]$env:CODE) }
$ex = [System.Management.Automation.ApplicationFailedException]::new($env:MESSAGE, $inner)
$got = Get-DiscoboxBlockedMessage $ex 'discobox.exe'
if ($got) { $got } else { '<none>' }
`
	const localized = "Das Programm discobox.exe konnte nicht ausgefuehrt werden"
	for _, shell := range powerShells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			for name, tc := range map[string]struct {
				code, message, sac, signature string
				want, not                     []string
			}{
				"smart app control and unsigned": {
					"4551", localized, "on", "NotSigned",
					[]string{"Smart App Control blocked discobox.exe", "not code-signed", "turn Smart App Control off", "removed it again"}, nil,
				},
				"matched by its text without the code": {
					"", "Program 'discobox.exe' failed to run: An Application Control policy has blocked this file", "on", "NotSigned",
					[]string{"turn Smart App Control off"}, nil,
				},
				"signed, so another policy": {
					"4551", localized, "on", "Valid",
					[]string{"an Application Control policy on this machine", "administrator", "v1.2.3"}, []string{"turn Smart App Control off"},
				},
				"smart app control off": {
					"4551", localized, "off", "NotSigned",
					[]string{"an Application Control policy on this machine"}, []string{"turn Smart App Control off"},
				},
				"any other failure": {
					"2", localized, "on", "NotSigned",
					[]string{"<none>"}, nil,
				},
			} {
				t.Run(name, func(t *testing.T) {
					//nolint:gosec // A PowerShell this test found on PATH, running the installer's own function.
					cmd := exec.CommandContext(t.Context(), shell, "-NoProfile", "-NonInteractive", "-Command", prelude)
					cmd.Env = append(clean(), "SCRIPT="+string(powerShellScript), "CODE="+tc.code,
						"MESSAGE="+tc.message, "SAC="+tc.sac, "SIGNATURE="+tc.signature)
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("%v:\n%s", err, out)
					}
					for _, want := range tc.want {
						if !strings.Contains(string(out), want) {
							t.Errorf("says %q, which lacks %q", out, want)
						}
					}
					for _, not := range tc.not {
						if strings.Contains(string(out), not) {
							t.Errorf("says %q, which should not contain %q", out, not)
						}
					}
				})
			}
		})
	}
}
