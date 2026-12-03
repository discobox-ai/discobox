package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/proxy/internal/wsframe"
)

// A credential swapped into a WebSocket handshake, in a header or a query
// value, reaches the origin, and an origin that repeats it in a message
// (an echo, a "connected as …" frame) has it reach the sandbox unchanged;
// neither the connection's stream capture nor any other spool file nor the
// audit database holds the real value, whether the connection's messages
// are inspected or copied.
func TestHTTPProxyKeepsAHandshakeSwapOutOfTheCapture(t *testing.T) {
	// The username puts a "/" in the token, which a query escapes.
	basic := func(secret string) string { return base64.StdEncoding.EncodeToString([]byte("b>?:" + secret)) }
	queryValue := url.QueryEscape(wsRealKey)
	jsonInner := strconv.Quote(wsRealKey)
	jsonInner = jsonInner[1 : len(jsonInner)-1]
	for name, tc := range map[string]struct {
		routes []string
		target string
		header string
		// sent is what the origin must have received for the swap.
		sent func(r *http.Request) bool
		// echoes are the forms the origin repeats the value in.
		echoes []string
	}{
		"header, copied": {
			routes: []string{"*"},
			target: "/?v=10",
			header: "Authorization: Bot " + wsSentinel + "\r\n",
			sent:   func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bot "+wsRealKey },
			echoes: []string{wsRealKey, "Bot " + wsRealKey, jsonInner},
		},
		"header, inspected": {
			routes: []string{wsGateway, "GET gateway.discord.gg"},
			target: "/?v=10",
			header: "Authorization: Bot " + wsSentinel + "\r\n",
			sent:   func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bot "+wsRealKey },
			echoes: []string{wsRealKey, jsonInner},
		},
		"basic token": {
			routes: []string{"*"},
			target: "/?v=10",
			header: "Authorization: Basic " + basic(wsSentinel) + "\r\n",
			sent:   func(r *http.Request) bool { return r.Header.Get("Authorization") == "Basic "+basic(wsRealKey) },
			echoes: []string{basic(wsRealKey), "Basic " + basic(wsRealKey)},
		},
		"basic token in a query": {
			routes: []string{"*"},
			target: "/?v=10&auth=" + url.QueryEscape(basic(wsSentinel)),
			sent:   func(r *http.Request) bool { return r.URL.Query().Get("auth") == basic(wsRealKey) },
			echoes: []string{basic(wsRealKey), url.QueryEscape(basic(wsRealKey)), "connected as /?v=10&auth=" + url.QueryEscape(basic(wsRealKey))},
		},
		"basic token written raw in a query": {
			routes: []string{"*"},
			target: "/?v=10&auth=" + basic(wsSentinel),
			sent:   func(r *http.Request) bool { return r.URL.Query().Get("auth") == basic(wsRealKey) },
			echoes: []string{basic(wsRealKey)},
		},
		"query": {
			routes: []string{"*"},
			target: "/?v=10&token=" + wsSentinel,
			sent:   func(r *http.Request) bool { return r.URL.Query().Get("token") == wsRealKey },
			echoes: []string{wsRealKey, queryValue, "connected as /?v=10&token=" + queryValue, jsonInner},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			origin := newWSOrigin()
			t.Cleanup(origin.Close)
			resolver := &wsResolver{grants: []secretroute.Grant{wsGrant(t, tc.routes...)}}
			proxy := startWSProxy(ctx, t, origin, resolver, 0)

			client := proxy.dialTarget(ctx, t, "gateway.discord.gg", tc.target, tc.header)
			if client.resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("status = %d", client.resp.StatusCode)
			}
			origin.mu.Lock()
			got := origin.handshakes[0]
			origin.mu.Unlock()
			if !tc.sent(got) {
				t.Fatalf("the origin's handshake does not carry the real value: %v %v", got.URL, got.Header)
			}

			// The origin also repeats the request it received, in whatever
			// spelling the proxy wrote it.
			echoes := append(slices.Clone(tc.echoes), "connected as "+got.URL.RequestURI())
			for _, echo := range echoes {
				message := `{"op":0,"t":"READY","d":"` + echo + `"}`
				origin.send(wsframe.Encode(wsframe.Text, []byte(message), false))
				if f := client.next(t); string(f.payload) != message {
					t.Fatalf("client got %s, want %s", f.payload, message)
				}
			}
			// A message of the client's own reaches the origin, so the
			// capture is known to have been written.
			client.send(t, clientFrame(true, wsframe.Text, `{"op":1,"d":4}`))
			if f, _ := origin.next(t); string(f.payload) != `{"op":1,"d":4}` {
				t.Fatalf("origin got %s", f.payload)
			}
			_ = client.conn.Close()

			exchange := waitForHTTPExchange(t, proxy.dbPath, "client_id = ? AND upgrade = ?", "sandbox-1", true)
			if exchange.Status != http.StatusSwitchingProtocols || exchange.StreamFile == "" {
				t.Fatalf("status %d stream %q", exchange.Status, exchange.StreamFile)
			}
			stream, err := os.ReadFile(filepath.Join(proxy.streams, filepath.FromSlash(exchange.StreamFile)))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(stream, []byte(`"op":0`)) || !bytes.Contains(stream, []byte(`{"op":1,"d":4}`)) {
				t.Fatal("the stream capture does not hold the connection's messages")
			}
			forms := append([]string{"dsc_REAL", basic(wsRealKey)}, tc.echoes...)
			if received := got.URL.RequestURI(); received != tc.target {
				// The swap wrote into the URL: the repeated URL holds it.
				forms = append(forms, "connected as "+received)
			}
			root, err := os.OpenRoot(proxy.streams)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				data, err := root.ReadFile(path)
				if err != nil {
					return err
				}
				for _, form := range forms {
					if bytes.Contains(data, []byte(form)) {
						t.Errorf("spool %s holds the swapped value as %q", path, form)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			assertNoRealKey(t, proxy.dbPath)
		})
	}
}
