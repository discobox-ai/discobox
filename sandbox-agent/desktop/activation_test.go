package desktop

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// The desktop is socket-activated from two directions -- a browser reaching the
// viewer on 6900, and an X client reaching :0 -- and the rule for both is that
// only deliberate use starts it. The Go half of that rule is tested against a
// live server in server_test.go; these are the parts of it that live in the
// image's unit files, where nothing else would catch a regression.

const (
	featureDir = "../features/desktop"
	unitDir    = featureDir + "/systemd"
)

func readUnit(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(unitDir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(body)
}

// directive is every value given for a key, across the whole unit: systemd
// treats a repeated key as a list, so reading only the first would miss one.
func directive(unit, key string) []string {
	var values []string
	for _, line := range strings.Split(unit, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(name) == key {
			values = append(values, strings.TrimSpace(value))
		}
	}
	return values
}

// The display's activation socket is a path on disk, and the X server that
// serves it must not delete that path. It did once: an ExecStartPre swept
// /tmp/.X11-unix/X0 away as stale state, which unlinked the socket file
// x11-display.socket had already bound. The listening unit still reported
// itself active, the first client through -- the one whose connection started
// the server -- still worked, and every later DISPLAY=:0 got "Can't open
// display", until something restarted the socket unit. Xorg does not listen
// on that path (see TestTheXServerDoesNotTakeOverItsActivationSocket), so it
// has no business removing it either.
func TestTheXServerDoesNotDeleteItsActivationSocket(t *testing.T) {
	listen := directive(readUnit(t, "x11-display.socket"), "ListenStream")
	if len(listen) != 1 {
		t.Fatalf("ListenStream = %q, want exactly one path", listen)
	}
	socketPath := listen[0]
	if !strings.HasPrefix(socketPath, "/") {
		t.Fatalf("ListenStream = %q, want a filesystem path", socketPath)
	}

	xvfb := readUnit(t, "xvfb.service")
	for _, key := range []string{"ExecStartPre", "ExecStartPost", "ExecStop", "ExecStopPost"} {
		for _, command := range directive(xvfb, key) {
			for _, field := range strings.Fields(command) {
				if strings.TrimSuffix(field, "/") == socketPath {
					t.Errorf("xvfb.service %s names %s, which x11-display.socket is listening on;\n"+
						"removing it makes :0 reachable exactly once per start", key, socketPath)
				}
			}
		}
	}
}

// Xorg must not listen on the activation socket's path itself, and must still
// be reachable over a unix socket while it runs.
//
// With xtrans's "unix" transport on, Xorg unlinks the file x11-display.socket
// bound, binds its own listener there, and unlinks that when it exits: after a
// stop, :0 has no socket file and nothing can start X again. Turning it off
// alone is not enough, though: every client would then reach Xorg over TCP
// through the proxy, where Xorg cannot read a client's credentials and refuses
// its MIT-SHM attaches -- and x11vnc exits on that refusal. The "local"
// transport is Linux's abstract socket, which libxcb tries before the file, so
// a running X serves its clients there and a stopped one is started through
// the file.
func TestTheXServerDoesNotTakeOverItsActivationSocket(t *testing.T) {
	starts := directive(readUnit(t, "xvfb.service"), "ExecStart")
	if len(starts) != 1 {
		t.Fatalf("xvfb.service ExecStart = %q, want exactly one", starts)
	}
	args := strings.Fields(starts[0])
	transports := map[string]string{}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-listen" || args[i] == "-nolisten" {
			transports[args[i+1]] = args[i]
		}
	}
	for transport, want := range map[string]string{"unix": "-nolisten", "local": "-listen", "tcp": "-listen"} {
		if got := transports[transport]; got != want {
			t.Errorf("xvfb.service ExecStart has %q for the %s transport, want %s %s:\n%s",
				got, transport, want, transport, starts[0])
		}
	}
}

// Reaching the viewer's port is not a request for a desktop. A port probe, a
// health check, or a preview link someone opens and closes all land on 6900 and
// activate this service, so it must not drag the X server up behind it -- the
// browser asking for a framebuffer size is what does that.
func TestTheViewerDoesNotPullUpTheDisplay(t *testing.T) {
	viewer := readUnit(t, "discobox-desktop.service")
	for _, key := range []string{"Requires", "Requisite", "Wants", "BindsTo", "PartOf", "Upholds"} {
		for _, value := range directive(viewer, key) {
			for _, unit := range strings.Fields(value) {
				if unit == "xvfb.service" || strings.HasPrefix(unit, "xfce4-session@") {
					t.Errorf("discobox-desktop.service has %s=%s; reaching port 6900 would start a desktop", key, unit)
				}
			}
		}
	}
}

// The session brings the server to its scale before it starts anything.
// scale.env carries only the launch-time half of a scale, and the viewer that
// applies the rest is not running when a program talking to :0 is what started
// X -- so without this, such a session starts GDK_SCALE=2 programs against a
// 96 DPI server: 2x widgets around 1x text.
func TestTheSessionPreparesTheServerScaleBeforeStarting(t *testing.T) {
	session := readUnit(t, "xfce4-session@.service")
	pre := directive(session, "ExecStartPre")
	for _, command := range pre {
		if strings.HasSuffix(strings.TrimPrefix(command, "-"), "discobox-sandbox-agent desktop prepare-session") {
			return
		}
	}
	t.Fatalf("xfce4-session@.service ExecStartPre = %q, want `discobox-sandbox-agent desktop prepare-session`", pre)
}

// A sandbox terminal has DISPLAY=:0, and a D-Bus client with a DISPLAY and no
// bus address autolaunches a bus through dbus-launch, which connects to :0 and
// so starts X and the whole desktop -- gh reading its keyring did that at every
// harness start (ADR 26-09-25-146). Terminals are therefore handed the session
// bus's socket, which has to be the path the socket unit listens on, and the
// bus it activates must not bring the display up behind it.
func TestTerminalsAreGivenTheSessionBusWithoutTheDisplay(t *testing.T) {
	body, err := os.ReadFile("../image.json")
	if err != nil {
		t.Fatalf("read image.json: %v", err)
	}
	var manifest struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		t.Fatalf("parse image.json: %v", err)
	}
	if manifest.Env["DISPLAY"] == "" {
		t.Fatal("image.json sets no DISPLAY; this test guards the bus that has to go with it")
	}

	listen := directive(readUnit(t, "discobox-session-bus.socket"), "ListenStream")
	if len(listen) != 1 || !strings.HasPrefix(listen[0], "/") {
		t.Fatalf("discobox-session-bus.socket ListenStream = %q, want exactly one path", listen)
	}
	want := "unix:path=" + listen[0]
	if got := manifest.Env["DBUS_SESSION_BUS_ADDRESS"]; got != want {
		t.Errorf("image.json DBUS_SESSION_BUS_ADDRESS = %q, want %q: without it a terminal's D-Bus client autolaunches through :0", got, want)
	}

	for _, unit := range []string{"xfce4-session@.service", "discobox-desktop.service"} {
		found := false
		for _, env := range directive(readUnit(t, unit), "Environment") {
			if value, ok := strings.CutPrefix(env, "DBUS_SESSION_BUS_ADDRESS="); ok {
				found = true
				if value != want {
					t.Errorf("%s DBUS_SESSION_BUS_ADDRESS = %q, want the terminals' %q", unit, value, want)
				}
			}
		}
		if !found {
			t.Errorf("%s sets no DBUS_SESSION_BUS_ADDRESS, want %q", unit, want)
		}
	}

	bus := readUnit(t, "discobox-session-bus.service")
	// A service the bus activates inherits the daemon's environment, so a GUI
	// one a terminal asks for -- Thunar -- needs the terminals' display, or it
	// exits with "cannot open display".
	if got := directive(bus, "Environment"); !slices.Contains(got, "DISPLAY="+manifest.Env["DISPLAY"]) {
		t.Errorf("discobox-session-bus.service Environment = %q, want DISPLAY=%s for the GUI services it activates", got, manifest.Env["DISPLAY"])
	}
	for _, key := range []string{"Requires", "Requisite", "Wants", "BindsTo", "PartOf", "Upholds"} {
		for _, value := range directive(bus, key) {
			for _, unit := range strings.Fields(value) {
				if unit == "xvfb.service" || strings.HasPrefix(unit, "xfce4-session@") || unit == "x11-display.socket" {
					t.Errorf("discobox-session-bus.service has %s=%s; a terminal reaching its bus would start a desktop", key, unit)
				}
			}
		}
	}
	// The socket unit owns the path. A runtime directory is removed when the
	// daemon stops, and would take the listening socket with it.
	if dirs := directive(bus, "RuntimeDirectory"); len(dirs) > 0 {
		t.Errorf("discobox-session-bus.service RuntimeDirectory = %q; stopping the daemon would unlink its activation socket", dirs)
	}
}

// Every unit that talks to the display is ordered After=xvfb.service, and the
// first of them is the socket proxy forwarding the very connection that started
// X. After= waits only for the X server to count as started, so that has to mean
// Xorg is accepting connections on 127.0.0.1:6000, not merely that it was
// forked: a Type=simple unit is started the instant its process exists, and the
// proxy then forwards that first client into "Connection refused".
func TestTheXServerIsStartedOnlyOnceItAcceptsConnections(t *testing.T) {
	xvfb := readUnit(t, "xvfb.service")
	if slices.Contains(directive(xvfb, "Type"), "notify") {
		return
	}
	for _, command := range directive(xvfb, "ExecStartPost") {
		if strings.Contains(command, "6000") {
			return
		}
	}
	t.Errorf("xvfb.service Type = %q with no ExecStartPost waiting for 127.0.0.1:6000;\n"+
		"units ordered after it start before Xorg listens, and the client that activated :0 is refused",
		directive(xvfb, "Type"))
}

// A client storing its first secret must get an answer, not a dialog. Ubuntu's
// gnome-keyring is activatable as the Secret Service on any session bus
// reading the standard service directories, and with no keyring yet it answers
// that store by asking for a new keyring password on :0, where nobody sees it:
// the client waits for good, and the prompt starts X behind it (#2616). So the
// bus reads its own config, which puts a directory of its own ahead of the
// standard ones, and the Secret Service there is a program that exits at once:
// the client gets an activation error and uses its own fallback, as it does on
// an image without gnome-keyring.
func TestTheSessionBusCannotActivateTheSecretService(t *testing.T) {
	var configPath string
	for _, start := range directive(readUnit(t, "discobox-session-bus.service"), "ExecStart") {
		for _, arg := range strings.Fields(start) {
			if arg == "--session" {
				t.Errorf("discobox-session-bus.service ExecStart has --session, which reads the stock config:\n%s", start)
			}
			if value, ok := strings.CutPrefix(arg, "--config-file="); ok {
				configPath = value
			}
		}
	}
	if configPath == "" {
		t.Fatal("discobox-session-bus.service ExecStart names no --config-file; the stock session config activates gnome-keyring")
	}

	placed := placedFiles(t)
	config := readPlaced(t, placed, configPath)
	dirs := serviceDirs(t, configPath, config)
	if len(dirs) == 0 || dirs[0] == "" {
		t.Fatalf("%s: the first service directory is %q, want one of the bus's own ahead of the standard ones", configPath, dirs)
	}

	maskPath := path.Join(dirs[0], "org.freedesktop.secrets.service")
	mask := readPlaced(t, placed, maskPath)
	entry := map[string]string{}
	for _, line := range strings.Split(mask, "\n") {
		line = strings.TrimSpace(line)
		if key, value, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			entry[key] = value
		}
	}
	if entry["Name"] != "org.freedesktop.secrets" {
		t.Errorf("%s Name = %q, want org.freedesktop.secrets", maskPath, entry["Name"])
	}
	if exec := strings.Fields(entry["Exec"]); len(exec) == 0 || (exec[0] != "/bin/false" && exec[0] != "/usr/bin/false") {
		t.Errorf("%s Exec = %q, want a program that exits non-zero at once", maskPath, entry["Exec"])
	}
}

// placedFiles maps each path the desktop feature places to its source in the
// feature's directory. Parsed rather than loaded: the build completes the
// feature's tree (its brand directory), and LoadFeature refuses it without
// that.
func placedFiles(t *testing.T) map[string]string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(featureDir, provisionspec.FileName))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := provisionspec.Parse(body)
	if err != nil {
		t.Fatalf("parse %s: %v", provisionspec.FileName, err)
	}
	placed := map[string]string{}
	for _, step := range spec.Steps {
		if step.File != nil {
			placed[step.File.Path] = step.File.Source
		}
	}
	return placed
}

func readPlaced(t *testing.T, placed map[string]string, target string) string {
	t.Helper()
	source, ok := placed[target]
	if !ok {
		t.Fatalf("the desktop feature places nothing at %s", target)
	}
	body, err := os.ReadFile(filepath.Join(featureDir, source))
	if err != nil {
		t.Fatalf("read %s: %v", source, err)
	}
	return string(body)
}

// serviceDirs is the service directories a bus config lists, in the order
// dbus-daemon reads them, with "" standing for the standard ones: the stock
// session config they come from, or the element that expands to them.
// dbus-daemon takes a name from the first directory that provides it.
func serviceDirs(t *testing.T, name, config string) []string {
	t.Helper()
	decoder := xml.NewDecoder(strings.NewReader(config))
	decoder.Strict = false
	var dirs []string
	var element string
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return dirs
		}
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		switch token := token.(type) {
		case xml.StartElement:
			element = token.Name.Local
			if element == "standard_session_servicedirs" {
				dirs = append(dirs, "")
			}
		case xml.EndElement:
			element = ""
		case xml.CharData:
			value := strings.TrimSpace(string(token))
			switch {
			case element == "servicedir":
				dirs = append(dirs, value)
			case element == "include" && value == "/usr/share/dbus-1/session.conf":
				dirs = append(dirs, "")
			}
		}
	}
}
