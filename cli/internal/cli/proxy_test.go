package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-faster/jx"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/cli/internal/portforward"
)

func sandboxWithPorts(t *testing.T, ports []sandboxapi.SandboxAgentListeningPort) apimodel.Sandbox {
	t.Helper()
	encoded, err := json.Marshal(ports)
	if err != nil {
		t.Fatalf("encode ports: %v", err)
	}
	var sandbox apimodel.Sandbox
	sandbox.Runtime.AgentStatus.SetTo(apiclientgen.SandboxRuntimeAgentStatus{"ports": jx.Raw(encoded)})
	return sandbox
}

func TestSandboxPortTargetsKeepsTheAddressToDial(t *testing.T) {
	sandbox := sandboxWithPorts(t, []sandboxapi.SandboxAgentListeningPort{
		{Port: 8080, Addresses: []string{"0.0.0.0"}, Protocol: "http"},
		{Port: 5432, Addresses: []string{"127.0.0.1"}, Protocol: "tcp"},
		{Port: 9000, Addresses: []string{"10.1.2.3"}, Protocol: "unknown"},
		{Port: 0, Addresses: []string{"0.0.0.0"}, Protocol: "tcp"},
		{Port: 5353, Addresses: []string{"0.0.0.0"}, Protocol: "udp"},
		{Port: 6900, Protocol: "http", Declared: sandboxapi.NewOptBool(true), ServiceId: sandboxapi.NewOptString("ai.discobox.desktop"), ServiceName: sandboxapi.NewOptString("Desktop")},
	})
	want := []portforward.Target{
		{Network: portforward.TCP, Host: "localhost", Port: 8080, Protocol: "http"},
		{Network: portforward.TCP, Host: "localhost", Port: 5432, Protocol: "tcp"},
		{Network: portforward.TCP, Host: "10.1.2.3", Port: 9000, Protocol: "unknown"},
		{Network: portforward.UDP, Host: "127.0.0.1", Port: 5353, Protocol: "udp"},
		{Network: portforward.TCP, Host: "localhost", Port: 6900, Protocol: "http", ServiceID: "ai.discobox.desktop", ServiceName: "Desktop"},
	}
	if got := sandboxPortTargets(sandbox); !reflect.DeepEqual(got, want) {
		t.Fatalf("sandboxPortTargets = %#v, want %#v", got, want)
	}
}

func TestSandboxPortTargetsIsEmptyWithoutAReport(t *testing.T) {
	var sandbox apimodel.Sandbox
	if got := sandboxPortTargets(sandbox); len(got) != 0 {
		t.Fatalf("sandboxPortTargets = %#v, want none", got)
	}
	sandbox.Runtime.AgentStatus.SetTo(apiclientgen.SandboxRuntimeAgentStatus{"ports": jx.Raw(`"not a list"`)})
	if got := sandboxPortTargets(sandbox); len(got) != 0 {
		t.Fatalf("sandboxPortTargets on malformed ports = %#v, want none", got)
	}
}

// The listing rows are the same report with the address dropped, so the two
// never disagree about which ports a sandbox is serving.
func TestSandboxListeningPortsIsTheSameReport(t *testing.T) {
	sandbox := sandboxWithPorts(t, []sandboxapi.SandboxAgentListeningPort{
		{Port: 8080, Addresses: []string{"0.0.0.0"}, Protocol: "http"},
	})
	ports := sandboxListeningPorts(sandbox)
	if len(ports) != 1 || ports[0].Number != 8080 || ports[0].Protocol != "http" {
		t.Fatalf("sandboxListeningPorts = %#v", ports)
	}
}

// A port's service name is its declaration's, which the box wrote, and the
// pane header draws the desktop's as a link label outside every pane's
// emulator: it arrives terminal-safe.
func TestSandboxListeningPortsEscapesTheServiceName(t *testing.T) {
	sandbox := sandboxWithPorts(t, []sandboxapi.SandboxAgentListeningPort{{
		Port: 6900, Addresses: []string{"0.0.0.0"}, Protocol: "http",
		ServiceId:   sandboxapi.NewOptString("ai.discobox.desktop"),
		ServiceName: sandboxapi.NewOptString("Desk\x1b]0;pwned\x07top"),
	}})
	ports := sandboxListeningPorts(sandbox)
	if len(ports) != 1 || ports[0].ServiceName != `Desk\x1b]0;pwned\atop` || ports[0].ServiceID != "ai.discobox.desktop" {
		t.Fatalf("sandboxListeningPorts = %#v", ports)
	}
}

// `discobox proxy` prints each forward event, and nearly everything in one is
// the box's: the port's service name and ID, the address it reported, and a
// refused tunnel's message carried in a dial error. Every line reaches the
// terminal escaped, whichever of them carries the sequence.
func TestProxyEventsArePrintedTerminalSafe(t *testing.T) {
	sandbox := sandboxWithPorts(t, []sandboxapi.SandboxAgentListeningPort{{
		Port: 8080, Addresses: []string{hostile}, Protocol: "http",
		ServiceId:   sandboxapi.NewOptString(hostile),
		ServiceName: sandboxapi.NewOptString(hostile),
	}})
	targets := sandboxPortTargets(sandbox)
	if len(targets) != 1 {
		t.Fatalf("sandboxPortTargets = %#v", targets)
	}
	var out bytes.Buffer
	say := proxyStatusLines(&out)
	for _, event := range []portforward.Event{
		{Kind: portforward.Bound, Target: targets[0], Local: 8080},
		{Kind: portforward.Renamed, Target: targets[0], Local: 8080},
		{Kind: portforward.DialFailed, Target: targets[0], Local: 8080, Err: errors.New("tunnel refused: " + hostile)},
	} {
		out.Reset()
		say(event.String())
		line := out.String()
		if strings.ContainsAny(line, "\x1b\x07\u202e") || !strings.Contains(line, hostileShown) {
			t.Errorf("%s event = %q, want it escaped", event.Kind, line)
		}
		if !strings.HasSuffix(line, "\n") || strings.Count(line, "\n") != 1 {
			t.Errorf("%s event = %q, want one line", event.Kind, line)
		}
	}
}

// A loopback or wildcard bind dials the name, so both loopback families are
// tried: a listener bound only to ::1 refuses 127.0.0.1.
func TestDialHostForPortPrefersLoopback(t *testing.T) {
	for _, testCase := range []struct {
		addresses []string
		want      string
	}{
		{nil, "localhost"},
		{[]string{"0.0.0.0"}, "localhost"},
		{[]string{"::"}, "localhost"},
		{[]string{"::1"}, "localhost"},
		{[]string{"10.1.2.3", "127.0.0.1"}, "localhost"},
		{[]string{"10.1.2.3"}, "10.1.2.3"},
		{[]string{""}, "localhost"},
	} {
		if got := dialHostForPort(testCase.addresses, portforward.TCP); got != testCase.want {
			t.Errorf("dialHostForPort(%v) = %q, want %q", testCase.addresses, got, testCase.want)
		}
	}
}

func TestSandboxTunnelWebSocketURL(t *testing.T) {
	tcp := portforward.Target{Network: portforward.TCP, Host: "127.0.0.1", Port: 8080}
	udp := portforward.Target{Network: portforward.UDP, Host: "127.0.0.1", Port: 5353}
	for _, testCase := range []struct {
		baseURL string
		target  portforward.Target
		want    string
	}{
		{"http://127.0.0.1:8080", tcp, "ws://127.0.0.1:8080/api/projects/proj-1/sandboxes/sbx-1/tcp/attach?host=127.0.0.1&port=8080"},
		{"https://discobox.example/", tcp, "wss://discobox.example/api/projects/proj-1/sandboxes/sbx-1/tcp/attach?host=127.0.0.1&port=8080"},
		// A unix endpoint keeps its scheme-less host: the HTTP client dials the
		// socket regardless of what the URL says.
		{"http://localhost", tcp, "ws://localhost/api/projects/proj-1/sandboxes/sbx-1/tcp/attach?host=127.0.0.1&port=8080"},
		// A UDP port rides its own tunnel (ADR 0109 §4).
		{"http://127.0.0.1:8080", udp, "ws://127.0.0.1:8080/api/projects/proj-1/sandboxes/sbx-1/udp/attach?host=127.0.0.1&port=5353"},
	} {
		got, err := sandboxTunnelWebSocketURL(testCase.baseURL, "proj-1", "sbx-1", testCase.target)
		if err != nil {
			t.Fatalf("sandboxTunnelWebSocketURL(%q): %v", testCase.baseURL, err)
		}
		if got != testCase.want {
			t.Errorf("sandboxTunnelWebSocketURL(%q, %s) = %q, want %q", testCase.baseURL, testCase.target.Network, got, testCase.want)
		}
	}
}

// A UDP port cannot be dialed by name the way a TCP one is — connecting a UDP
// socket never fails, so nothing would fall back to the other family — so it is
// dialed at a literal loopback in a family it is bound in (ADR 0109 §5).
func TestDialHostForAUDPPortIsALiteralLoopback(t *testing.T) {
	for _, testCase := range []struct {
		addresses []string
		want      string
	}{
		{nil, "127.0.0.1"},
		{[]string{"0.0.0.0"}, "127.0.0.1"},
		{[]string{"127.0.0.1"}, "127.0.0.1"},
		{[]string{"::"}, "::1"},
		{[]string{"::1"}, "::1"},
		{[]string{"::", "0.0.0.0"}, "127.0.0.1"},
		{[]string{"10.1.2.3"}, "10.1.2.3"},
		{[]string{"10.1.2.3", "::1"}, "::1"},
	} {
		if got := dialHostForPort(testCase.addresses, portforward.UDP); got != testCase.want {
			t.Errorf("dialHostForPort(%v, udp) = %q, want %q", testCase.addresses, got, testCase.want)
		}
	}
}

func TestParseProxyPortsReadsATransportSuffix(t *testing.T) {
	got, err := parseProxyPorts([]string{"8080", "5432/tcp", "5353/udp", "53/UDP"})
	if err != nil {
		t.Fatalf("parseProxyPorts: %v", err)
	}
	want := []portforward.Target{
		{Network: portforward.TCP, Host: "localhost", Port: 8080},
		{Network: portforward.TCP, Host: "localhost", Port: 5432},
		{Network: portforward.UDP, Host: "127.0.0.1", Port: 5353},
		{Network: portforward.UDP, Host: "127.0.0.1", Port: 53},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseProxyPorts = %#v, want %#v", got, want)
	}
	for _, bad := range []string{"http", "0", "70000", "53/sctp", "/udp"} {
		if _, err := parseProxyPorts([]string{bad}); err == nil {
			t.Errorf("parseProxyPorts(%q) accepted it", bad)
		}
	}
}

func TestProxyTargetsForwardsEverythingReportedByDefault(t *testing.T) {
	reported := []portforward.Target{{Host: "127.0.0.1", Port: 8080}, {Host: "127.0.0.1", Port: 5432}}
	if got := proxyTargets(reported, nil); !reflect.DeepEqual(got, reported) {
		t.Fatalf("proxyTargets with no --port = %#v, want every reported port", got)
	}
}

// A named port is forwarded before the sandbox has reported it, and keeps what
// the report says about it once it has — matched on its transport as well as
// its number, since the TCP and UDP ports of a number are two ports.
func TestProxyTargetsForwardsNamedPortsWhetherOrNotReported(t *testing.T) {
	reported := []portforward.Target{
		{Network: portforward.TCP, Host: "10.1.2.3", Port: 5432, Protocol: "tcp"},
		{Network: portforward.UDP, Host: "::1", Port: 53, Protocol: "udp"},
	}
	requested, err := parseProxyPorts([]string{"5432", "9999", "53/udp", "53"})
	if err != nil {
		t.Fatalf("parseProxyPorts: %v", err)
	}
	want := []portforward.Target{
		{Network: portforward.TCP, Host: "10.1.2.3", Port: 5432, Protocol: "tcp"},
		{Network: portforward.TCP, Host: "localhost", Port: 9999},
		{Network: portforward.UDP, Host: "::1", Port: 53, Protocol: "udp"},
		{Network: portforward.TCP, Host: "localhost", Port: 53},
	}
	if got := proxyTargets(reported, requested); !reflect.DeepEqual(got, want) {
		t.Fatalf("proxyTargets = %#v, want %#v", got, want)
	}
	if got := proxyTargets(nil, requested[1:2]); !reflect.DeepEqual(got, []portforward.Target{{Network: portforward.TCP, Host: "localhost", Port: 9999}}) {
		t.Fatalf("proxyTargets with no listing = %#v", got)
	}
}

// The desktop refuses a browser without its access token, so proxy says the
// link that opens it: the local end of the forward, with the token the
// discobox reports on its desktop's service.
func TestProxyDesktopLinkCarriesTheToken(t *testing.T) {
	listing := `{"services":[{"id":"api","name":"API","status":"running"},` +
		`{"id":"ai.discobox.desktop","name":"Desktop","status":"stopped","accessToken":"a/b+c"}]}`
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/projects/project-1/sandboxes/sbx-1/services" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(listing))
	}))
	t.Cleanup(server.Close)
	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	desktop := portforward.Target{Port: 6900, Protocol: "http", ServiceID: "ai.discobox.desktop"}
	for address, want := range map[string]string{
		"127.0.0.1":   "http://localhost:6901/?token=a%2Fb%2Bc",
		"0.0.0.0":     "http://localhost:6901/?token=a%2Fb%2Bc",
		"192.168.1.5": "http://192.168.1.5:6901/?token=a%2Fb%2Bc",
		"::1":         "http://localhost:6901/?token=a%2Fb%2Bc",
		"fd00::5":     "http://[fd00::5]:6901/?token=a%2Fb%2Bc",
	} {
		got, err := proxyDesktopLink(t.Context(), client, "project-1", "sbx-1", address, desktop, 6901)
		if err != nil || got != want {
			t.Errorf("bound at %s: link = %q, %v, want %q", address, got, err, want)
		}
	}
	// An agent that predates the token reports none, and its desktop opens
	// without one.
	listing = `{"services":[{"id":"ai.discobox.desktop","name":"Desktop","status":"stopped"}]}`
	if got, err := proxyDesktopLink(t.Context(), client, "project-1", "sbx-1", "127.0.0.1", desktop, 6901); err != nil || got != "http://localhost:6901/" {
		t.Errorf("an older agent's desktop: link = %q, %v, want http://localhost:6901/", got, err)
	}
}
