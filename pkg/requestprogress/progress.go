// Package requestprogress carries transient request progress in informational
// HTTP responses. The final status and JSON body keep their ordinary contract.
package requestprogress

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"sync"
	"time"
)

const Header = "X-Discobox-Progress"

// heartbeat is how often a phase still under way is reported again. A relay
// that bounds a call by its silence (the pool agent's gate, two minutes) is
// kept open by it, so it stays well inside the shortest such window. A
// variable only so this package's tests can shorten it.
var heartbeat = 30 * time.Second

type reporterKey struct{}

// Report publishes a phase change for this request; empty means the phase ended.
// While a phase is set, the middleware repeats it on a heartbeat until it ends
// or the final response is written.
func Report(ctx context.Context, text string) {
	if report, ok := ctx.Value(reporterKey{}).(func(string)); ok {
		report(text)
	}
}

// WithReporter attaches report as the receiver of this request's phases. The
// middleware attaches the response's; a test attaches its own to observe what
// a service reports.
func WithReporter(ctx context.Context, report func(string)) context.Context {
	return context.WithValue(ctx, reporterKey{}, report)
}

// Middleware attaches the response's progress writer to the request. Callers
// report from the handler's goroutine before the final response is written;
// the heartbeat is serialized with those reports and with the final response.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := &progressWriter{w: w, header: http.Header{}}
		defer p.finish()
		next.ServeHTTP(p, r.WithContext(WithReporter(r.Context(), p.report)))
	})
}

// progressWriter is the handler's ResponseWriter while progress may still be
// written. The handler fills a header map of its own: a 102 sends whatever the
// underlying header map holds, so the heartbeat, writing from a timer, must
// never share a map the handler is still filling. The handler's headers reach
// the underlying map when its final response begins.
type progressWriter struct {
	w      http.ResponseWriter
	header http.Header

	mu    sync.Mutex
	phase string
	final bool
	beat  *time.Timer
}

func (p *progressWriter) report(text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.final {
		return
	}
	p.phase = text
	p.writeProgressLocked()
	if text != "" && p.beat == nil {
		p.beat = time.AfterFunc(heartbeat, p.repeat)
	}
}

func (p *progressWriter) repeat() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.final || p.phase == "" {
		p.beat = nil
		return
	}
	p.writeProgressLocked()
	p.beat.Reset(heartbeat)
}

func (p *progressWriter) writeProgressLocked() {
	p.w.Header().Set(Header, p.phase)
	p.w.WriteHeader(http.StatusProcessing)
	p.w.Header().Del(Header)
}

// finish ends progress: nothing is written as progress once the final
// response has begun or the handler has returned.
func (p *progressWriter) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.final {
		return
	}
	p.final = true
	if p.beat != nil {
		p.beat.Stop()
		p.beat = nil
	}
	dst := p.w.Header()
	for name, values := range p.header {
		dst[name] = values
	}
	p.header = dst
}

func (p *progressWriter) Header() http.Header {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.header
}

// WriteHeader ends progress, a handler's own informational response included:
// from then on the handler writes to the underlying response directly.
func (p *progressWriter) WriteHeader(code int) {
	p.finish()
	p.w.WriteHeader(code)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.finish()
	return p.w.Write(b)
}

func (p *progressWriter) Flush() {
	p.finish()
	if f, ok := p.w.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (p *progressWriter) Unwrap() http.ResponseWriter { return p.w }

// Observe receives phase changes while a request is pending. It composes with
// any existing HTTP trace. A client that does not observe still gets normal JSON.
func Observe(ctx context.Context, report func(string)) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
			if code == http.StatusProcessing && report != nil {
				report(header.Get(Header))
			}
			return nil
		},
	})
}
