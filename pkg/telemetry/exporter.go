package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// sampler samples new traces by a ratio that changes while the process runs. A
// span with a local parent follows its parent, so a trace is whole or absent.
type sampler struct {
	root atomic.Pointer[sdktrace.Sampler]
}

func newSampler() *sampler {
	s := &sampler{}
	s.set(false, 0)
	return s
}

func (s *sampler) set(enabled bool, ratio float64) {
	next := sdktrace.NeverSample()
	if enabled {
		next = sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
	}
	s.root.Store(&next)
}

func (s *sampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	return (*s.root.Load()).ShouldSample(p)
}

func (s *sampler) Description() string { return "PoolSettings" }

// exporter is one target's exporter for one signal, with the exports under way
// through it.
type exporter[E any] struct {
	exporter E
	client   *http.Client
	// status is the collector's last answer (recordingClient).
	status *atomic.Int64
	ctx    context.Context
	cancel context.CancelFunc

	// users and retired are guarded by the slot's lock; idle is closed when the
	// exporter is retired and its last user is done.
	users   int
	retired bool
	idle    chan struct{}
}

func newExporter[E any](ctx context.Context, made E, client *http.Client, status *atomic.Int64) *exporter[E] {
	ctx, cancel := context.WithCancel(ctx) //nolint:gosec // G118: retire calls it.
	return &exporter[E]{exporter: made, client: client, status: status, ctx: ctx, cancel: cancel, idle: make(chan struct{})}
}

// retire gives the exports under way through a replaced exporter up to limit to
// finish, then cancels them and closes its connections. The exporters' own
// Shutdown is not called: the metric one waits for an export without a bound,
// and neither holds anything the client does not.
func (e *exporter[E]) retire(limit time.Duration) {
	if e == nil {
		return
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-e.idle:
	case <-e.ctx.Done():
	case <-timer.C:
	}
	e.cancel()
	<-e.idle
	e.client.CloseIdleConnections()
}

// slot holds a signal's current exporter, nil while the signal is off.
type slot[E any] struct {
	mu      sync.Mutex
	current *exporter[E]
}

// swap puts next in place and returns the exporter it replaced, for its caller
// to retire.
func (s *slot[E]) swap(next *exporter[E]) *exporter[E] {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.current
	s.current = next
	if old != nil {
		old.retired = true
		if old.users == 0 {
			close(old.idle)
		}
	}
	return old
}

// export runs send with the current exporter, or not at all when there is none.
// It reports whether there was one, and send's error unless the exporter was
// canceled meanwhile.
func (s *slot[E]) export(ctx context.Context, send func(ctx context.Context, exporter E) error) (sent bool, status int, err error) {
	s.mu.Lock()
	e := s.current
	if e == nil {
		s.mu.Unlock()
		return false, 0, nil
	}
	e.users++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if e.users--; e.users == 0 && e.retired {
			close(e.idle)
		}
	}()
	ctx, cancel := context.WithCancel(ctx) //nolint:gosec // G118: retire calls it.
	defer cancel()
	defer context.AfterFunc(e.ctx, cancel)()
	err = send(ctx, e.exporter)
	if e.ctx.Err() != nil {
		return false, 0, nil
	}
	return true, int(e.status.Load()), err
}

// spanExporter is what the tracer provider exports through.
type spanExporter struct {
	resource *resource.Resource
	slot     slot[sdktrace.SpanExporter]
	log      exportLog
}

// ExportSpans never fails: the SDK's own report of an error would log its text,
// which can hold a collector's response body (exportLog).
func (e *spanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	exported := exportedSpans(spans, e.resource)
	if len(exported) == 0 {
		return nil
	}
	sent, status, err := e.slot.export(ctx, func(ctx context.Context, to sdktrace.SpanExporter) error {
		return to.ExportSpans(ctx, exported)
	})
	if sent {
		e.log.record(status, err)
	}
	return nil
}

func (e *spanExporter) Shutdown(context.Context) error { return nil }

// metricExporter is what the meter provider exports through.
type metricExporter struct {
	resource *resource.Resource
	slot     slot[sdkmetric.Exporter]
	log      exportLog
}

// Temporality is fixed, because the reader asks for it once, when it is made.
func (e *metricExporter) Temporality(kind sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(kind)
}

func (e *metricExporter) Aggregation(kind sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(kind)
}

// Export never fails, for the reason ExportSpans does not.
func (e *metricExporter) Export(ctx context.Context, data *metricdata.ResourceMetrics) error {
	sent, status, err := e.slot.export(ctx, func(ctx context.Context, to sdkmetric.Exporter) error {
		return to.Export(ctx, &metricdata.ResourceMetrics{Resource: e.resource, ScopeMetrics: data.ScopeMetrics})
	})
	if sent {
		e.log.record(status, err)
	}
	return nil
}

func (e *metricExporter) ForceFlush(context.Context) error { return nil }
func (e *metricExporter) Shutdown(context.Context) error   { return nil }

// failureLogInterval is how often a signal that keeps failing is logged again.
const failureLogInterval = 10 * time.Minute

// exportLog logs a signal's failed exports: the first, one every
// failureLogInterval while they go on, and the first that works again. It says
// what went wrong without the error's text where that could hold a response
// body.
type exportLog struct {
	logger *slog.Logger
	signal string

	mu       sync.Mutex
	failing  bool
	failures int
	logged   time.Time
}

// reset starts over, for a new target.
func (l *exportLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failing, l.failures = false, 0
}

func (l *exportLog) record(status int, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil {
		if l.failing {
			l.logger.Info("telemetry exports work again", "signal", l.signal, "failures", l.failures)
		}
		l.failing, l.failures = false, 0
		return
	}
	l.failures++
	if l.failing && time.Since(l.logged) < failureLogInterval {
		return
	}
	l.failing, l.logged = true, time.Now()
	l.logger.Warn("telemetry export failed; what it held is dropped", "signal", l.signal, "reason", exportFailure(status, err), "failures", l.failures)
}

// exportFailure says why an export failed. The exporters put a collector's
// response body in their errors, so an answer is described by its status alone.
func exportFailure(status int, err error) string {
	var request *url.Error
	switch {
	case status >= 200 && status <= 299:
		return "the collector did not take everything it was sent"
	case status != 0:
		return fmt.Sprintf("the collector answered %d %s", status, http.StatusText(status))
	case errors.As(err, &request):
		// Without the URL, whose path can be a credential.
		return request.Err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "the collector did not answer in time"
	default:
		return "the export could not be sent"
	}
}

// recordingClient is client with its own request bound and a record of the last
// answer's status, zero when there was none. It does not follow a redirect,
// which would resend the headers to another host, and it empties the body of an
// answer that is not a success, so that no error can repeat it.
func recordingClient(client *http.Client) (*http.Client, *atomic.Int64) {
	status := &atomic.Int64{}
	copied := *client
	copied.Timeout = requestTimeout
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	copied.Transport = statusRecorder{next: client.Transport, status: status}
	return &copied, status
}

type statusRecorder struct {
	next   http.RoundTripper
	status *atomic.Int64
}

func (r statusRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.status.Store(0)
	resp, err := r.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	r.status.Store(int64(resp.StatusCode))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.CopyN(io.Discard, resp.Body, 64<<10)
		_ = resp.Body.Close()
		resp.Body = http.NoBody
	}
	return resp, nil
}

func (r statusRecorder) CloseIdleConnections() {
	if closer, ok := r.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}
