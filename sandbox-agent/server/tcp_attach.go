package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// streamDialTimeout bounds how long a stream attach waits to connect before
// rejecting the upgrade, so a caller gets a prompt, clean failure instead of a
// silently-closed websocket.
const streamDialTimeout = 10 * time.Second

// attachTCPTunnelHTTP serves an SSH direct-tcpip channel's tunnel (ADR 0024
// §3): dial host:port from inside the sandbox-agent process, which shares the
// sandbox's network namespace, so "localhost" resolves the way the user
// meant it — unlike the pool-agent's container-IP-only /http/{port} route.
//
// Unlike the exec attach websocket (which relays a shim's own already-framed
// socket byte-for-byte), a TCP connection carries no framing of its own: this
// handler actively wraps/unwraps execstream/frame Input/Stdout/CloseInput
// around the raw bytes, which is also what lets it express a TCP half-close
// (ADR 0024 §4) that a raw-bytes websocket could not.
func (h *handler) attachTCPTunnelHTTP(w http.ResponseWriter, r *http.Request) {
	host := r.URL.Query().Get("host")
	portText := r.URL.Query().Get("port")
	port, err := strconv.Atoi(portText)
	if host == "" || err != nil || port < 1 || port > 65535 {
		writeJSON(w, http.StatusBadRequest, sandboxapi.ErrorResponse{Error: "host and a valid port query parameter are required"})
		return
	}

	dialCtx, cancel := context.WithTimeout(r.Context(), streamDialTimeout)
	var dialer net.Dialer
	address := net.JoinHostPort(host, portText)
	conn, err := dialer.DialContext(dialCtx, "tcp", address)
	cancel()
	if err != nil {
		h.attachStream(w, r, nil, fmt.Errorf("dial %s: %w", address, err), "tcp", address)
		return
	}
	target, ok := conn.(*net.TCPConn)
	if !ok {
		_ = conn.Close()
		h.attachStream(w, r, nil, fmt.Errorf("tcp dial returned %T", conn), "tcp", address)
		return
	}
	h.attachStream(w, r, target, nil, "tcp", address)
}

func (h *handler) attachUnixTunnelHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		writeJSON(w, http.StatusBadRequest, sandboxapi.ErrorResponse{Error: "an absolute Unix socket path is required"})
		return
	}

	user, err := h.execs.ResolveUser(execs.CreateRequest{})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, sandboxapi.ErrorResponse{Error: err.Error()})
		return
	}
	dialCtx, cancel := context.WithTimeout(r.Context(), streamDialTimeout)
	conn, err := execs.DialUnix(dialCtx, user, path)
	cancel()
	h.attachStream(w, r, conn, err, "unix", path)
}

type streamConn interface {
	net.Conn
	CloseWrite() error
}

func (h *handler) attachStream(w http.ResponseWriter, r *http.Request, conn streamConn, dialErr error, network, address string) {
	if dialErr != nil {
		// A failed dial is reported before the websocket upgrade.
		writeJSON(w, http.StatusBadGateway, sandboxapi.ErrorResponse{Error: dialErr.Error()})
		return
	}
	defer conn.Close()

	wsConn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "done")
	// A tunnel is a client of this sandbox as much as an attached terminal is,
	// and no shim counts it: hold the idle stop off for as long as it is open
	// (ADR 0108 §2).
	release := h.autostop.Hold(network + " tunnel to " + address)
	defer release()
	ctx := r.Context()
	wsNetConn := websocket.NetConn(ctx, wsConn, websocket.MessageBinary)
	defer wsNetConn.Close()

	pumpStreamToFrames(conn, wsNetConn)
}

// pumpStreamToFrames blocks until both sides are done. The websocket side is read
// in one goroutine (Input/CloseInput -> the target) while this goroutine
// reads the target and writes Stdout frames.
//
// Each direction ends on its own. A target read EOF means the target is done
// sending and says so with CloseOutput, the mirror of the CloseInput the client
// sends when it is done sending; the tunnel closes when the *websocket* side
// ends, because until then the client may still be sending data the target can
// still receive. Ending the whole tunnel on the target's EOF — which is what
// this did — cuts off exactly that.
func pumpStreamToFrames(target streamConn, wsConn net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer target.Close()
		for {
			f, err := frame.Read(wsConn)
			if err != nil {
				return
			}
			switch f.Type {
			case frame.Input:
				if _, err := target.Write(f.Payload); err != nil {
					return
				}
			case frame.CloseInput:
				// The SSH client is done sending, not done reading: a TCP
				// half-close, not a full close (ADR 0024 §4's reason for
				// reusing execstream/frame instead of raw bytes).
				_ = target.CloseWrite()
			}
		}
	}()

	buf := make([]byte, 32*1024)
	for {
		n, err := target.Read(buf)
		if n > 0 {
			if werr := frame.Write(wsConn, frame.Stdout, buf[:n]); werr != nil {
				_ = wsConn.Close()
				_ = target.Close()
				break
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Half-close, not a close: the client is told the target is
				// finished, and goes on sending until it is finished too.
				_ = frame.Write(wsConn, frame.CloseOutput, nil)
			} else {
				// A read that failed is not a read that ended. Saying so
				// beats a silent close the client can only guess at.
				_ = frame.Write(wsConn, frame.Error, []byte(err.Error()))
			}
			break
		}
	}
	<-done
	_ = wsConn.Close()
}
