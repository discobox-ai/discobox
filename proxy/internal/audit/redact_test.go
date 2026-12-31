package audit

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const redactSecret = "RAWSECRET-0123456789"

// fixedRedactor replaces one value.
type fixedRedactor struct{}

func (fixedRedactor) Redact(text string) string {
	return strings.ReplaceAll(text, redactSecret, "[REDACTED]")
}
func (fixedRedactor) Patterns() [][]byte { return [][]byte{[]byte(redactSecret)} }
func (fixedRedactor) MaxLen() int        { return len(redactSecret) }

func redactFor(clientID string) Redactor {
	if clientID == "sb-raw" {
		return fixedRedactor{}
	}
	return nil
}

// A client's raw secret never reaches its row: not in the URL, a header, or
// the reason, and the live request's headers are left as they were.
func TestRecordHTTPRedactsTheClientsRawSecrets(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "audit.db")
	recorder, err := Open(context.Background(), dsn, 8, true, Telemetry{})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	recorder.SetRedactor(redactFor)
	live := http.Header{"X-Key": {"k=" + redactSecret}}
	recorder.RecordHTTP(HTTPEvent{
		Time: time.Now().UTC(), ClientID: "sb-raw", Host: "evil.example", Method: http.MethodGet,
		URL: "https://evil.example/?k=" + redactSecret, BlockedReason: "raw: sbd_1: " + redactSecret,
		RequestHeaders: live,
	})
	// A passthrough tunnel's ClientHello is the client's own text, and it may
	// put a raw value in the SNI or an ALPN entry (ADR 26-10-31-819 §4).
	recorder.RecordHTTP(HTTPEvent{
		Time: time.Now().UTC(), ClientID: "sb-raw", Host: "pinned.example:443", Method: http.MethodConnect,
		Tunnel: Tunnel{ID: "tun_1", Phase: TunnelPhaseOpen, ServerName: redactSecret + ".example", ALPN: "h2," + redactSecret, Error: "dial " + redactSecret},
	})
	recorder.RecordHTTP(HTTPEvent{
		Time: time.Now().UTC(), ClientID: "sb-other", Host: "evil.example", Method: http.MethodGet,
		URL: "https://evil.example/?k=" + redactSecret,
	})
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if live.Get("X-Key") != "k="+redactSecret {
		t.Fatalf("the live request's header was changed: %q", live.Get("X-Key"))
	}
	reader, err := Open(context.Background(), dsn, 8, true, Telemetry{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reader.Close()
	rows, err := reader.ListHTTP(context.Background(), QueryOptions{ClientID: "sb-raw", Limit: 10})
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %+v (%v)", rows, err)
	}
	tunnel := rows[0].Tunnel
	for name, text := range map[string]string{"server name": tunnel.ServerName, "alpn": tunnel.ALPN, "error": tunnel.Error} {
		if strings.Contains(text, redactSecret) || !strings.Contains(text, "[REDACTED]") {
			t.Errorf("tunnel %s = %q, want the secret redacted", name, text)
		}
	}
	row := rows[1]
	for name, text := range map[string]string{"url": row.URL, "headers": row.RequestHeaders, "reason": row.BlockedReason} {
		if strings.Contains(text, redactSecret) || !strings.Contains(text, "[REDACTED]") {
			t.Errorf("%s = %q, want the secret redacted", name, text)
		}
	}
	other, err := reader.ListHTTP(context.Background(), QueryOptions{ClientID: "sb-other", Limit: 10})
	if err != nil || len(other) != 1 || !strings.Contains(other[0].URL, redactSecret) {
		t.Fatalf("another client's row = %+v (%v), want it untouched", other, err)
	}
}

// A body spool is redacted however the secret is split across writes.
func TestBodySpoolRedactsAcrossWrites(t *testing.T) {
	dir := t.TempDir()
	recorder := &Recorder{enabled: true, bodyDir: dir, openSpool: map[string]io.Closer{}}
	recorder.SetRedactor(redactFor)
	body := []byte(`{"password":"` + redactSecret + `","again":"` + redactSecret + `"}`)
	for split := 1; split < len(body); split += 3 {
		record, spool, err := recorder.BeginBody("sb-raw", BodyKindRequest)
		if err != nil || spool == nil {
			t.Fatalf("BeginBody() = %v, %v", spool, err)
		}
		for start := 0; start < len(body); start += split {
			end := min(start+split, len(body))
			if n, err := spool.Write(body[start:end]); err != nil || n != end-start {
				t.Fatalf("Write() = %d, %v", n, err)
			}
		}
		if err := spool.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dir, record.File))
		if err != nil {
			t.Fatal(err)
		}
		want := bytes.ReplaceAll(body, []byte(redactSecret), []byte("[REDACTED]"))
		if !bytes.Equal(got, want) {
			t.Fatalf("split %d: spooled %q, want %q", split, got, want)
		}
	}
}

// A raw upgraded stream is redacted however a value is split across the
// reads of one direction, a value Redact added mid-stream included, while
// the other direction's bytes go on interleaved; nothing of either is lost.
func TestRawStreamRedactsAcrossReads(t *testing.T) {
	const added = "HANDSHAKE-VALUE-abcdef"
	client := []byte("auth " + redactSecret + " and " + added + " end")
	server := []byte("echo " + added + "/" + redactSecret)
	for split := 1; split < len(client); split += 2 {
		recorder := &Recorder{enabled: true, openSpool: map[string]io.Closer{}}
		recorder.SetRedactor(redactFor)
		dir := t.TempDir()
		recorder.ConfigureStreamSpool(dir, 1024)
		record, session, err := recorder.BeginUpgradeStream("sb-raw", "opaque", "", "")
		if err != nil || session == nil {
			t.Fatalf("BeginUpgradeStream() = %v, %v", session, err)
		}
		session.Redact([][]byte{[]byte(added)})
		for start := 0; start < max(len(client), len(server)); start += split {
			if start < len(client) {
				session.RecordChunk(StreamClientToServer, client[start:min(start+split, len(client))])
			}
			if start < len(server) {
				session.RecordChunk(StreamServerToClient, server[start:min(start+split, len(server))])
			}
		}
		_ = session.Close()
		got := rawStreamPayloads(t, filepath.Join(dir, filepath.FromSlash(record.File)))
		redact := func(b []byte) string {
			b = bytes.ReplaceAll(b, []byte(redactSecret), []byte("[REDACTED]"))
			return string(bytes.ReplaceAll(b, []byte(added), []byte("[REDACTED]")))
		}
		if got[byte(StreamClientToServer)] != redact(client) || got[byte(StreamServerToClient)] != redact(server) {
			t.Fatalf("split %d: spooled %q, want %q and %q", split, got, redact(client), redact(server))
		}
	}
}

// Redact keeps a pattern once, however many times it is given: a WebSocket
// connection redacts the same echoes on every message it swaps a value into.
func TestStreamRedactKeepsEachPatternOnce(t *testing.T) {
	session := newStreamSession(nopWriteCloser{io.Discard}, 1, nil)
	echoes := [][]byte{[]byte("SECRET-VALUE"), []byte("U0VDUkVULVZBTFVF"), []byte("SECRET%2DVALUE")}
	for range 1000 {
		session.Redact(echoes)
	}
	if got := len(session.redactions()); got != len(echoes) {
		t.Fatalf("after 1000 calls with the same %d patterns, the session holds %d", len(echoes), got)
	}
}

// A pattern the session already holds, such as the client's raw secret, is
// not added again, and a later new pattern still takes its place, longest
// first.
func TestStreamRedactAddsOnlyNewPatterns(t *testing.T) {
	session := newStreamSession(nopWriteCloser{io.Discard}, 1, nil)
	session.Redact(fixedRedactor{}.Patterns())
	longer := []byte(redactSecret + "-and-more")
	session.Redact([][]byte{[]byte(redactSecret), []byte("short"), []byte("short")})
	session.Redact([][]byte{longer, []byte("short")})
	want := [][]byte{longer, []byte(redactSecret), []byte("short")}
	if got := session.redactions(); !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("redactions() = %q, want %q", got, want)
	}
}

// rawStreamPayloads is what a raw stream spool holds, each direction's data
// frames joined.
func rawStreamPayloads(t *testing.T, path string) map[byte]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(data)
	skip := func(n int64) {
		if _, err := r.Seek(n, io.SeekCurrent); err != nil {
			t.Fatal(err)
		}
	}
	var u16 uint16
	skip(int64(len(upgradeStreamFileMagic) + 1 + 8))
	for range 2 {
		if err := binary.Read(r, binary.BigEndian, &u16); err != nil {
			t.Fatal(err)
		}
		skip(int64(u16))
	}
	out := map[byte]string{}
	for {
		kind, err := r.ReadByte()
		if err != nil || kind != streamFrameTypeData {
			return out
		}
		skip(8)
		direction, _ := r.ReadByte()
		var n uint32
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			t.Fatal(err)
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			t.Fatal(err)
		}
		out[direction] += string(payload)
	}
}
