// Package telemetrytest is an OTLP/HTTP collector for tests, and an outbound
// proxy that leads to one. Only tests import it.
package telemetrytest

import (
	"bytes"
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// Collector keeps what is exported to it. It takes any base URL.
type Collector struct {
	*httptest.Server

	t        testing.TB
	mu       sync.Mutex
	answer   func(http.ResponseWriter)
	spans    []*tracev1.Span
	metrics  []*metricsv1.Metric
	resource []map[string]string
	headers  []http.Header
	paths    []string
	raw      bytes.Buffer
}

// NewCollector starts a collector on loopback.
func NewCollector(t testing.TB) *Collector {
	t.Helper()
	c := &Collector{t: t}
	c.Server = httptest.NewServer(c)
	t.Cleanup(c.Close)
	return c
}

// NewTLSCollector is NewCollector over TLS, for the host example.com. Its
// certificate is Server.Certificate.
func NewTLSCollector(t testing.TB) *Collector {
	t.Helper()
	c := &Collector{t: t}
	c.Server = httptest.NewTLSServer(c)
	t.Cleanup(c.Close)
	return c
}

// Answer has the collector answer every export with answer and keep none of it.
func (c *Collector) Answer(answer func(http.ResponseWriter)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answer = answer
}

func (c *Collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.headers = append(c.headers, r.Header.Clone())
	c.paths = append(c.paths, r.URL.Path)
	if c.answer != nil {
		c.answer(w)
		return
	}
	unzipped, err := gzip.NewReader(r.Body)
	if err != nil {
		c.t.Errorf("an export is not gzip: %v", err)
		return
	}
	body, err := io.ReadAll(unzipped)
	if err != nil {
		c.t.Errorf("read an export: %v", err)
		return
	}
	c.raw.Write(body)
	switch {
	case strings.HasSuffix(r.URL.Path, "/v1/traces"):
		var export collectortrace.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &export); err != nil {
			c.t.Errorf("decode traces: %v", err)
		}
		for _, from := range export.GetResourceSpans() {
			c.resource = append(c.resource, attributes(from.GetResource().GetAttributes()))
			for _, scope := range from.GetScopeSpans() {
				c.spans = append(c.spans, scope.GetSpans()...)
			}
		}
	case strings.HasSuffix(r.URL.Path, "/v1/metrics"):
		var export collectormetrics.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &export); err != nil {
			c.t.Errorf("decode metrics: %v", err)
		}
		for _, from := range export.GetResourceMetrics() {
			c.resource = append(c.resource, attributes(from.GetResource().GetAttributes()))
			for _, scope := range from.GetScopeMetrics() {
				c.metrics = append(c.metrics, scope.GetMetrics()...)
			}
		}
	default:
		c.t.Errorf("an export to %s", r.URL.Path)
	}
}

func attributes(list []*commonv1.KeyValue) map[string]string {
	out := map[string]string{}
	for _, kv := range list {
		out[kv.GetKey()] = kv.GetValue().GetStringValue()
	}
	return out
}

// Spans are the spans received, in order.
func (c *Collector) Spans() []*tracev1.Span {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.spans)
}

// SpanNames are the names of Spans.
func (c *Collector) SpanNames() []string {
	var names []string
	for _, span := range c.Spans() {
		names = append(names, span.GetName())
	}
	return names
}

// MetricNames are the names of the metrics received, each once.
func (c *Collector) MetricNames() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var names []string
	for _, m := range c.metrics {
		if !slices.Contains(names, m.GetName()) {
			names = append(names, m.GetName())
		}
	}
	return names
}

// Count is the last value received of a counter, or how many values a histogram
// held, summed over its series, and how many series it had.
func (c *Collector) Count(name string) (total int64, series int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.metrics {
		if m.GetName() != name {
			continue
		}
		total = 0
		series = len(m.GetSum().GetDataPoints()) + len(m.GetHistogram().GetDataPoints())
		for _, point := range m.GetSum().GetDataPoints() {
			total += point.GetAsInt()
		}
		for _, point := range m.GetHistogram().GetDataPoints() {
			total += int64(point.GetCount()) //nolint:gosec // A test's count.
		}
	}
	return total, series
}

// Resources are the resource attributes of each export.
func (c *Collector) Resources() []map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.resource)
}

// Header is the value of one header in each export, those refused included.
func (c *Collector) Header(name string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var values []string
	for _, header := range c.headers {
		values = append(values, header.Get(name))
	}
	return values
}

// Contains reports whether any export held text.
func (c *Collector) Contains(text string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Contains(c.raw.Bytes(), []byte(text))
}

// Outbound is an outbound HTTP proxy that leads each HOST:PORT it knows to a
// server on loopback, and refuses any other.
type Outbound struct {
	*httptest.Server

	mu     sync.Mutex
	routes map[string]string
	asked  []string
}

// NewOutbound starts an Outbound. routes gives each HOST:PORT its server's
// address.
func NewOutbound(t testing.TB, routes map[string]string) *Outbound {
	t.Helper()
	o := &Outbound{routes: routes}
	o.Server = httptest.NewServer(o)
	t.Cleanup(o.Close)
	return o
}

// Asked is every HOST:PORT the proxy was asked for.
func (o *Outbound) Asked() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.asked)
}

func (o *Outbound) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "80")
	}
	o.mu.Lock()
	o.asked = append(o.asked, host)
	address, known := o.routes[host]
	o.mu.Unlock()
	if !known {
		http.Error(w, "no route to "+host, http.StatusBadGateway)
		return
	}
	var dialer net.Dialer
	if r.Method != http.MethodConnect {
		transport := &http.Transport{DialContext: dialer.DialContext, DisableCompression: true, DisableKeepAlives: true}
		out := r.Clone(r.Context())
		out.RequestURI = ""
		out.URL.Scheme, out.URL.Host = "http", address
		resp, err := transport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for name, values := range resp.Header {
			w.Header()[name] = values
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	to, err := dialer.DialContext(r.Context(), "tcp", address)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer to.Close()
	from, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer from.Close()
	if _, err := io.WriteString(from, "HTTP/1.1 200 OK\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(to, buffered); done <- struct{}{} }()
	go func() { _, _ = io.Copy(from, to); done <- struct{}{} }()
	<-done
}
