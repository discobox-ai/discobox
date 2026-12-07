package server

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/version"
	"github.com/discobox-ai/discobox/server/internal/transport/carrierhub"
)

// Every way this server stops on purpose says why in the log before it starts
// stopping (#1792): a signal, a POST /shutdown, or a listener that failed.
// A server stopping cleanly exits 0, and what it logs while it tears down —
// a reconcile pass ending in "context canceled" — names nothing; this line is
// the only record of what stopped it.

// ShutdownOnSignal returns a context canceled by SIGINT or SIGTERM, having
// logged which signal arrived first, so that every "context canceled" the
// shutdown causes comes after the line saying what caused it. The cause is
// the context's cause (context.Cause). stop unregisters the signals.
func ShutdownOnSignal(parent context.Context) (context.Context, context.CancelFunc) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	consoleEvent := watchConsoleEvents()
	ctx, stop := cancelOnSignal(parent, signals, func(sig os.Signal) string {
		return describeSignal(sig, runtime.GOOS, consoleEvent())
	})
	return ctx, func() {
		signal.Stop(signals)
		stop()
	}
}

func cancelOnSignal(parent context.Context, signals <-chan os.Signal, describe func(os.Signal) string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	go func() {
		select {
		case sig := <-signals:
			cause := fmt.Errorf("received %s", describe(sig))
			log.Printf("shutting down: %v", cause)
			cancel(cause)
		case <-ctx.Done():
		}
	}()
	return ctx, func() { cancel(context.Canceled) }
}

// describeSignal names a shutdown signal and, on Windows, the console event Go
// raised it for. Go folds Ctrl+C and Ctrl+Break into SIGINT, and a console
// close, logoff and system shutdown into SIGTERM; event is the one
// watchConsoleEvents saw, or empty when it saw none, and then the signal is
// described by every event it stands for.
func describeSignal(sig os.Signal, goos, event string) string {
	name := sig.String()
	switch sig {
	case os.Interrupt:
		name = "SIGINT"
	case syscall.SIGTERM:
		name = "SIGTERM"
	}
	if goos != "windows" {
		return name
	}
	if event != "" {
		return name + " (" + event + ")"
	}
	switch sig {
	case os.Interrupt:
		return name + " (Ctrl+C or Ctrl+Break in the server's console)"
	case syscall.SIGTERM:
		return name + " (the server's console was closed, the user logged off, or Windows is shutting down)"
	}
	return name
}

// shutdownOnCancel stops the HTTP server through shutdown once ctx is done.
// The cause was logged by whoever canceled it (ShutdownOnSignal). ctx is
// already done when this fires, so the drain deadline comes from a fresh
// context; using ctx would abort the shutdown at once.
func shutdownOnCancel(ctx context.Context, shutdown func(context.Context) error) {
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown: %v", err)
	}
}

// shutdownRoute serves POST /shutdown: it logs who asked and why, answers,
// and then stops the HTTP server through shutdown.
func shutdownRoute(shutdown func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		log.Printf("shutting down: asked to over the API %s", describeShutdownRequest(r))
		w.WriteHeader(http.StatusAccepted)
		go func() {
			// Long enough for the 202 to reach the caller before the
			// listener closes under it.
			time.Sleep(50 * time.Millisecond)
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := shutdown(shutdownCtx); err != nil {
				log.Printf("shutdown request: %v", err)
			}
		}()
	}
}

// maxShutdownReason bounds what a caller's reason adds to the log.
const maxShutdownReason = 512

// describeShutdownRequest says which listener a shutdown request arrived on,
// who sent it as far as the connection knows, and the reason the caller gave.
func describeShutdownRequest(r *http.Request) string {
	var b strings.Builder
	if listener, ok := r.Context().Value(listenerKey{}).(string); ok && listener != "" {
		fmt.Fprintf(&b, "on %s ", listener)
	}
	fmt.Fprintf(&b, "by %s", describePeer(r))
	reason := strings.TrimSpace(r.Header.Get(endpoint.ShutdownReasonHeader))
	if reason == "" {
		// Every caller this version ships sends one; one that does not is
		// older than this server, or not a discobox client.
		b.WriteString(", which gave no reason")
		return b.String()
	}
	if len(reason) > maxShutdownReason {
		reason = reason[:maxShutdownReason] + "…"
	}
	// Quoted: the reason is the caller's text, and must not forge log lines.
	b.WriteString(": ")
	b.WriteString(strconv.Quote(reason))
	return b.String()
}

// describePeer names the other end of a request's connection the best way its
// transport can: an iroh peer's proven identity, a pool's control-plane
// stream, a local client's process, or its network address.
func describePeer(r *http.Request) string {
	conn, _ := r.Context().Value(acceptedConnKey{}).(net.Conn)
	switch conn := conn.(type) {
	case *endpoint.IrohPeerConn:
		return "iroh peer " + conn.Peer.String()
	case *carrierhub.Conn:
		return "pool " + conn.PoolID + " over its control-plane stream"
	case nil:
	default:
		if pid, ok := endpoint.PeerPID(conn); ok {
			return "process " + strconv.Itoa(pid)
		}
	}
	if addr := r.RemoteAddr; addr != "" && addr != "@" {
		return addr
	}
	return "an unidentified client"
}

type listenerKey struct{}

type acceptedConnKey struct{}

// baseContext tells every request which of the server's listeners it arrived
// on, by the address the startup log printed for it.
func baseContext(listener net.Listener) context.Context {
	ctx := context.Background()
	if l, ok := listener.(serverListener); ok {
		ctx = context.WithValue(ctx, listenerKey{}, l.display)
	}
	return ctx
}

// takeoverShutdownReason is what a server starting on the same data directory
// or endpoint tells the one it asks to leave.
func takeoverShutdownReason(why string) string {
	reason := fmt.Sprintf("server %s (process %d) is starting and %s", version.String(), os.Getpid(), why)
	if handoff := os.Getenv("DISCOBOX_SERVER_HANDOFF"); handoff != "" {
		reason += ", handing off " + handoff + " from a CLI replacing an older server"
	}
	return reason
}
