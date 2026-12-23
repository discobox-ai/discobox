package rexexec

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/discobox-ai/x/shorttmp"
)

func TestAPCFilter(t *testing.T) {
	message := "\x1b_rex1;42;{\"type\":\"x\"}\x1b\\"
	stream := "a\x1b[1mb" + message + "c\x1b_rex1;7;other\x1b\\d" + message
	want := "a\x1b[1mbc\x1b_rex1;7;other\x1b\\d"
	// Every split of the stream into two writes filters the same.
	for split := 0; split <= len(stream); split++ {
		f := apcFilter{prefix: []byte("\x1b_rex1;42;")}
		got := string(f.write([]byte(stream[:split]))) + string(f.write([]byte(stream[split:])))
		if got != want {
			t.Fatalf("split at %d: got %q, want %q", split, got, want)
		}
	}
	// One byte at a time.
	f := apcFilter{prefix: []byte("\x1b_rex1;42;")}
	var got []byte
	for i := range len(stream) {
		got = append(got, f.write([]byte{stream[i]})...)
	}
	if string(got) != want {
		t.Fatalf("bytewise: got %q", got)
	}
}

// An output mark is taken out however the stream splits it, and reported; one
// that is not whole is the program's own, and left.
func TestAPCFilterTakesOutputMarks(t *testing.T) {
	mark := string(NewOutputMark())
	other := string(NewOutputMark())
	cut := mark[:len(mark)-len(markSuffix)]
	stream := "a" + mark + "b\x1b" + mark + cut + "c" + markSuffix + "d" + other
	want := "ab\x1b" + cut + "c" + markSuffix + "d"
	for split := 0; split <= len(stream); split++ {
		f := apcFilter{prefix: []byte("\x1b_rex1;42;")}
		got := string(f.write([]byte(stream[:split]))) + string(f.write([]byte(stream[split:])))
		if got != want {
			t.Fatalf("split at %d: got %q, want %q", split, got, want)
		}
		if string(f.mark) != other {
			t.Fatalf("split at %d: the last mark is %q, want %q", split, f.mark, other)
		}
	}
}

// A data connection says hello with its ticket, takes the welcome's nonce,
// and passes on the program's output without the snapshot it opens with, which
// is as many messages as its length takes, or the messages carrying that
// nonce.
func TestDialData(t *testing.T) {
	ticket := []byte("0123456789abcdef")
	snapshot, err := os.ReadFile("ghostsnp/testdata/rex-1.0.1.ghostsnp")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(shorttmp.Dir(t), "s.sock")
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/data" {
			http.NotFound(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{dataProtocol}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_, hello, err := conn.Read(ctx)
		if err != nil || hello[0] != 0x01 || string(hello[1:]) != string(ticket) {
			_ = conn.Close(websocket.StatusPolicyViolation, "bad hello")
			return
		}
		welcome := make([]byte, 32)
		welcome[0] = 0x81
		binary.LittleEndian.PutUint64(welcome[24:], 99)
		for _, message := range [][]byte{welcome, snapshot[:100], snapshot[100:], []byte("out\x1b_rex1;99;{}"), []byte("\x1b\\put")} {
			if err := conn.Write(ctx, websocket.MessageBinary, message); err != nil {
				return
			}
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := DialData(ctx, socket, base64.RawURLEncoding.EncodeToString(ticket))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var got []byte
	for {
		data, err := stream.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) != websocket.StatusNormalClosure && !errors.Is(err, context.Canceled) {
				t.Fatalf("read: %v", err)
			}
			break
		}
		got = append(got, data...)
	}
	if string(got) != "output" {
		t.Fatalf("got %q", got)
	}
}
