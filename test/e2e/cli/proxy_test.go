package cli

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Each test that forwards a port uses a port of its own, since they all bind
// ports of this machine and run at the same time. The local port can still be
// another one, when something else here has the port, so the tests read it from
// what proxy prints.
//
// A wrong --address is not tested here: #2980.
func TestProxy(t *testing.T) {
	t.Parallel()
	t.Run("Forwarding a port with --port serves the box's page here and prints each connection", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		serve(t, id, 8080)
		proxy := follow(t, "proxy", id, "--port", "8080").onStderr()
		local := waitListening(t, proxy, 8080)
		if got, want := proxy.lines()[0], "Forwarding ports from "+id+" (Ctrl-C to stop)"; got != want {
			t.Fatalf("first line = %q, want %q", got, want)
		}
		checkPage(t, local)
		opened := regexp.MustCompile(fmt.Sprintf(`^%d -> discobox 8080: connection from 127\.0\.0\.1:\d+$`, local))
		line := proxy.waitLine(t, 0, opened.String(), opened.MatchString)
		ended := proxy.lines()[line-1] + " ended"
		proxy.waitLine(t, line, ended, func(line string) bool { return line == ended })
	})

	t.Run("Forwarding without --port picks up a port the box starts to listen on later", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		serve(t, id, 9080)
		proxy := follow(t, "proxy", id).onStderr()
		checkPage(t, waitListening(t, proxy, 9080))
		serve(t, id, 9090)
		checkPage(t, waitListening(t, proxy, 9090))
	})

	t.Run("Forwarding a port whose number is taken here uses the next free one and says so", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		serve(t, id, 8180)
		first := waitListening(t, follow(t, "proxy", id, "--port", "8180").onStderr(), 8180)
		second := waitListening(t, follow(t, "proxy", id, "--port", "8180").onStderr(), 8180)
		// waitListening checks that a line with another port says why.
		if second <= first {
			t.Fatalf("local ports = %d and then %d, want the second above the first", first, second)
		}
		checkPage(t, second)
		checkPage(t, first)
	})

	t.Run("Forwarding a port nothing listens on in the box prints that the connection was refused", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		proxy := follow(t, "proxy", id, "--port", "7777").onStderr()
		local := waitListening(t, proxy, 7777)
		if status, body, err := fetch(t, local, "/"); err == nil {
			t.Fatalf("fetch = %d %q, want it to fail", status, body)
		}
		start := fmt.Sprintf("%d -> discobox 7777: connect to localhost:7777:", local)
		proxy.waitLine(t, 0, start+" ... connection refused", func(line string) bool {
			return strings.HasPrefix(line, start) && strings.HasSuffix(line, "connection refused")
		})
		proxy.running(t)
	})

	t.Run("Interrupting a proxy ends it and closes its port", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		serve(t, id, 8280)
		proxy := follow(t, "proxy", id, "--port", "8280").onStderr()
		local := waitListening(t, proxy, 8280)
		checkPage(t, local)
		if err := proxy.cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		// The interrupt itself ends the command, which a shell shows as exit
		// code 130.
		if got, want := proxy.waitEnd(t).String(), "signal: interrupt"; got != want {
			t.Fatalf("proxy ended with %q, want %q", got, want)
		}
		if status, body, err := fetch(t, local, "/index.html"); err == nil {
			t.Fatalf("fetch = %d %q, want it to fail to connect", status, body)
		} else if !strings.Contains(err.Error(), "connection refused") {
			t.Fatalf("fetch: %v, want connection refused", err)
		}
	})

	for _, tc := range []struct{ name, port, stderr string }{
		{"A --port that is not a number is refused", "abc", `--port "abc": "abc" is not a port number`},
		{"A --port above the highest port is refused", "99999", `--port "99999": "99999" is not a port number`},
		{"A --port with a protocol other than tcp or udp is refused", "8080/sctp", `--port "8080/sctp": "sctp" is not tcp or udp`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkRefused(t, try(t, "proxy", noShortID, "--port", tc.port), tc.stderr+"\n")
		})
	}

	t.Run("An --interval that is not a duration is refused", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "proxy", noShortID, "--interval", "nope"), "invalid argument \"nope\" for \"--interval\" flag: time: invalid duration \"nope\"\n")
	})

	t.Run("Forwarding from a box that does not exist says that nothing matches it", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "proxy", noShortID), noShortIDError)
	})

	t.Run("Forwarding from two boxes at once is refused", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "proxy", noShortID, "extra"), "accepts at most 1 arg(s), received 2\n")
	})
}

const page = "hello-from-box\n"

// serve starts a web server on the port in the box, whose index.html is page,
// and waits until it listens. The test's end stops it.
func serve(t *testing.T, id string, port int) {
	t.Helper()
	server := follow(t, "exec", id, "--", "sh", "-c",
		fmt.Sprintf("mkdir -p /tmp/www && cd /tmp/www && echo hello-from-box > index.html && exec python3 -u -m http.server %d", port))
	want := fmt.Sprintf("Serving HTTP on 0.0.0.0 port %d ", port)
	server.waitLine(t, 0, want, func(line string) bool { return strings.HasPrefix(line, want) })
}

// waitListening waits until proxy says which local port the box's port has, and
// returns it. A local port with another number must come with the reason.
func waitListening(t *testing.T, proxy *stream, port int) int {
	t.Helper()
	// proxy leaves "(http)" out until the box has reported what the port
	// speaks.
	listening := regexp.MustCompile(fmt.Sprintf(`^listening on (\d+) -> discobox %d(?: \(http\))?( \(%d was taken\))?$`, port, port))
	n := proxy.waitLine(t, 0, listening.String(), listening.MatchString)
	line := proxy.lines()[n-1]
	match := listening.FindStringSubmatch(line)
	local, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatal(err)
	}
	if moved := local != port; moved != (match[2] != "") {
		t.Fatalf("line = %q, want \"(%d was taken)\" only with another local port", line, port)
	}
	return local
}

// checkPage checks that the local port answers with the page of the box's web
// server.
func checkPage(t *testing.T, port int) {
	t.Helper()
	status, body, err := fetch(t, port, "/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || body != page {
		t.Fatalf("http://localhost:%d/index.html = %d %q, want 200 %q", port, status, body, page)
	}
}

// fetch gets a page from a port of this machine, over a connection of its own.
func fetch(t *testing.T, port int, path string) (status int, body string, err error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://localhost:%d%s", port, path), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close() //nolint:errcheck // Read to its end below.
	text, err := io.ReadAll(res.Body)
	return res.StatusCode, string(text), err
}
