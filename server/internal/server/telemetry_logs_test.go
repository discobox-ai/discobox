package server

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/discobox-ai/discobox/server/internal/config"
)

// otlpLogReceiver is a test OTLP/HTTP collector that keeps every log record
// and span it is sent, with the log records' resource attributes.
type otlpLogReceiver struct {
	*httptest.Server

	mu       sync.Mutex
	records  []*logsv1.LogRecord
	spans    []*tracev1.Span
	resource map[string]string
}

func newOTLPLogReceiver(t *testing.T) *otlpLogReceiver {
	t.Helper()
	r := &otlpLogReceiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		switch req.URL.Path {
		case "/v1/logs":
			var export collectorlogs.ExportLogsServiceRequest
			if err := proto.Unmarshal(body, &export); err != nil {
				t.Errorf("decode log export: %v", err)
				return
			}
			for _, rl := range export.GetResourceLogs() {
				r.resource = map[string]string{}
				for _, kv := range rl.GetResource().GetAttributes() {
					r.resource[kv.GetKey()] = kv.GetValue().GetStringValue()
				}
				for _, sl := range rl.GetScopeLogs() {
					r.records = append(r.records, sl.GetLogRecords()...)
				}
			}
		case "/v1/traces":
			var export collectortrace.ExportTraceServiceRequest
			if err := proto.Unmarshal(body, &export); err != nil {
				t.Errorf("decode trace export: %v", err)
				return
			}
			for _, rs := range export.GetResourceSpans() {
				for _, ss := range rs.GetScopeSpans() {
					r.spans = append(r.spans, ss.GetSpans()...)
				}
			}
		default:
			t.Errorf("export to %s, want /v1/logs or /v1/traces", req.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(r.Close)
	return r
}

// record returns the exported record whose body is message, or nil.
func (r *otlpLogReceiver) record(message string) *logsv1.LogRecord {
	for _, rec := range r.records {
		if rec.GetBody().GetStringValue() == message {
			return rec
		}
	}
	return nil
}

// restoreGlobalLogging puts back the global logger provider and the default
// loggers, which a failed test may leave installed.
func restoreGlobalLogging(t *testing.T) {
	t.Helper()
	provider, logger := otel.GetLoggerProvider(), slog.Default()
	writer, prefix, flags := log.Writer(), log.Prefix(), log.Flags()
	t.Cleanup(func() {
		if otel.GetLoggerProvider() != provider {
			otel.SetLoggerProvider(provider)
		}
		slog.SetDefault(logger)
		log.SetOutput(writer)
		log.SetPrefix(prefix)
		log.SetFlags(flags)
	})
}

// logInTracedRequest serves one request through otelhttp, as Run wraps the
// router, to a handler that logs with the request's context and with
// log.Printf.
func logInTracedRequest(t *testing.T, traceparent string) {
	t.Helper()
	handler := otelhttp.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slog.InfoContext(r.Context(), "inside the request", "sandbox", "sbx_1")
		log.Printf("log.Printf inside the request")
		w.WriteHeader(http.StatusNoContent)
	}), "discobox-server")
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/default/sandboxes", nil)
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
	handler.ServeHTTP(httptest.NewRecorder(), req)
}

// With OTEL_LOGS_EXPORTER=otlp, the server's slog and log.Printf records reach
// the collector under the server's resource, and a record logged with a traced
// request's context carries that request's trace and span IDs.
func TestTelemetryExportsLogsWithTraceContext(t *testing.T) {
	receiver := newOTLPLogReceiver(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=staging")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_TRACES_SAMPLER", "")
	restoreGlobalTelemetry(t)
	restoreGlobalLogging(t)
	captureLog(t)

	shutdown, err := initTelemetry(context.Background(), TelemetryOptions{
		TracesEnabled: true,
		LogsEnabled:   true,
		LogOutput:     config.LogOutputBoth,
	})
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	logInTracedRequest(t, "00-"+traceID+"-00f067aa0ba902b7-01")
	slog.Warn("outside any request", "pool", "pool_1")
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if got := receiver.resource["service.name"]; got != "discobox-server" {
		t.Errorf("service.name = %q, want discobox-server (resource %v)", got, receiver.resource)
	}
	if got := receiver.resource["deployment.environment"]; got != "staging" {
		t.Errorf("deployment.environment = %q, want staging", got)
	}
	inside := receiver.record("inside the request")
	if inside == nil {
		t.Fatalf("the slog record logged in the request was not exported; got %d records", len(receiver.records))
	}
	if got := hex.EncodeToString(inside.GetTraceId()); got != traceID {
		t.Errorf("record trace ID = %q, want the traceparent's %s", got, traceID)
	}
	var httpSpan *tracev1.Span
	for _, span := range receiver.spans {
		if hex.EncodeToString(span.GetParentSpanId()) == "00f067aa0ba902b7" {
			httpSpan = span
		}
	}
	if httpSpan == nil {
		t.Fatalf("the request's HTTP span was not exported (%d spans)", len(receiver.spans))
	}
	if got, want := hex.EncodeToString(inside.GetSpanId()), hex.EncodeToString(httpSpan.GetSpanId()); got != want {
		t.Errorf("record span ID = %q, want the request's span %s", got, want)
	}
	var attr string
	for _, kv := range inside.GetAttributes() {
		if kv.GetKey() == "sandbox" {
			attr = kv.GetValue().GetStringValue()
		}
	}
	if attr != "sbx_1" {
		t.Errorf("record attribute sandbox = %q, want sbx_1", attr)
	}
	if inside.GetSeverityText() != "INFO" {
		t.Errorf("record severity = %q, want INFO", inside.GetSeverityText())
	}

	printf := receiver.record("log.Printf inside the request")
	if printf == nil {
		t.Fatal("the log.Printf line was not exported")
	}
	if len(printf.GetTraceId()) != 0 {
		t.Errorf("a log.Printf record has no context, yet carries trace ID %x", printf.GetTraceId())
	}
	outside := receiver.record("outside any request")
	if outside == nil {
		t.Fatal("the record logged outside a request was not exported")
	}
	if len(outside.GetTraceId()) != 0 || outside.GetSeverityText() != "WARN" {
		t.Errorf("record outside a request: trace %x severity %q, want none and WARN", outside.GetTraceId(), outside.GetSeverityText())
	}
}

// Each logOutput sends records where it says, and stopping puts the console
// back as it was, for a logger still holding the writer it took too: under
// otlp, that logger's lines reach the console again rather than a provider
// that has shut down.
func TestTelemetryLogOutputChoosesWhereRecordsGo(t *testing.T) {
	for _, tc := range []struct {
		output            string
		console, exported bool
		enabled           bool
	}{
		{output: config.LogOutputBoth, console: true, exported: true, enabled: true},
		{output: config.LogOutputOTLP, exported: true, enabled: true},
		{output: config.LogOutputConsole, console: true, enabled: true},
		// OTEL_LOGS_EXPORTER unset: the default both is the console alone.
		{output: config.LogOutputBoth, console: true},
	} {
		name := tc.output
		if !tc.enabled {
			name = "export off"
		}
		t.Run(name, func(t *testing.T) {
			receiver := newOTLPLogReceiver(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)
			restoreGlobalTelemetry(t)
			restoreGlobalLogging(t)
			console := captureLog(t)
			writer, logger := log.Writer(), slog.Default()

			shutdown, err := initTelemetry(context.Background(), TelemetryOptions{LogsEnabled: tc.enabled, LogOutput: tc.output})
			if err != nil {
				t.Fatalf("initTelemetry: %v", err)
			}
			if !tc.enabled && (log.Writer() != writer || slog.Default() != logger) {
				t.Fatal("with log export off, initTelemetry changed the default loggers")
			}
			slog.Info("an slog record", "pool", "pool_1")
			log.Printf("a log.Printf line")
			slog.Debug("a debug record")
			// A logger of its own that took log.Writer() while export was
			// on, as iroh's does, and is still writing after it stops.
			own := log.New(log.Writer(), "own: ", 0)
			if err := shutdown(context.Background()); err != nil {
				t.Fatalf("shutdown: %v", err)
			}
			if log.Writer() != writer || slog.Default() != logger {
				t.Fatal("shutdown did not put the console back")
			}
			own.Print("after stopping")

			out := console.String()
			wantConsole := "own: after stopping\n"
			if tc.console {
				wantConsole = "INFO an slog record pool=pool_1\na log.Printf line\n" + wantConsole
			}
			if out != wantConsole {
				t.Errorf("console = %q, want %q", out, wantConsole)
			}
			receiver.mu.Lock()
			defer receiver.mu.Unlock()
			if receiver.record("own: after stopping") != nil {
				t.Error("a line written after shutdown was exported")
			}
			if tc.exported {
				if receiver.record("an slog record") == nil || receiver.record("a log.Printf line") == nil {
					t.Errorf("collector got %d records, want the slog record and the log.Printf line", len(receiver.records))
				}
				if receiver.record("a debug record") != nil {
					t.Error("a debug record was exported; records below Info are dropped")
				}
			} else if len(receiver.records) != 0 {
				t.Errorf("collector got %d records, want none", len(receiver.records))
			}
		})
	}
}

// The console handler writes an slog record as slog's own default handler
// does, groups and quoting included, so turning log export on with the
// console kept leaves the console's lines as they were.
func TestConsoleHandlerMatchesSlogDefault(t *testing.T) {
	restoreGlobalLogging(t)
	emit := func(logger *slog.Logger) {
		logger.With("server", "a b").WithGroup("req").Info("hello \"world\"", "n", 3, slog.Group("g", "k", "v=w"))
		logger.Error("no attributes")
	}

	console := captureLog(t)
	emit(slog.Default())
	want := console.String()

	var buf syncBuffer
	emit(slog.New(newConsoleHandler(log.New(&buf, "", 0))))
	if got := buf.String(); got != want {
		t.Fatalf("console handler wrote\n%s\nslog's default handler wrote\n%s", got, want)
	}
	if !strings.Contains(want, "req.n=3") {
		t.Fatalf("slog's default output %q lacks the grouped attribute this test means to compare", want)
	}
}

// With the log package's own flags, a log.Printf line and a line from a logger
// of its own built on log.Writer(), as iroh's is, reach the console with one
// time each, as with export off. The exported copy of the log.Printf line has
// the log package's header taken off; the other is exported whole.
func TestTelemetryLogsKeepTheConsoleLinesOfWritersOnLogWriter(t *testing.T) {
	receiver := newOTLPLogReceiver(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)
	restoreGlobalTelemetry(t)
	restoreGlobalLogging(t)
	var console syncBuffer
	log.SetOutput(&console)
	log.SetPrefix("")
	log.SetFlags(log.LstdFlags)

	shutdown, err := initTelemetry(context.Background(), TelemetryOptions{LogsEnabled: true, LogOutput: config.LogOutputBoth})
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	if log.Flags() != log.LstdFlags {
		t.Fatalf("log flags = %d with export on, want the %d they were", log.Flags(), log.LstdFlags)
	}
	log.Printf("a log.Printf line")
	own := log.New(log.Writer(), "iroh: ", log.Ltime|log.Lmicroseconds)
	own.Print("a handshake")
	slog.Info("an slog record")
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	// Still holding the writer it took while export was on, as iroh's does.
	own.Print("after stopping")

	lines := strings.Split(strings.TrimSuffix(console.String(), "\n"), "\n")
	want := []*regexp.Regexp{
		regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d a log\.Printf line$`),
		regexp.MustCompile(`^iroh: \d\d:\d\d:\d\d\.\d{6} a handshake$`),
		regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d INFO an slog record$`),
		regexp.MustCompile(`^iroh: \d\d:\d\d:\d\d\.\d{6} after stopping$`),
	}
	if len(lines) != len(want) {
		t.Fatalf("console = %q, want %d lines", console.String(), len(want))
	}
	for i, re := range want {
		if !re.MatchString(lines[i]) {
			t.Errorf("console line %d = %q, want it to match %s", i, lines[i], re)
		}
	}
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if receiver.record("a log.Printf line") == nil {
		t.Errorf("the log.Printf line was not exported without its header; got %d records", len(receiver.records))
	}
	var whole bool
	for _, rec := range receiver.records {
		body := rec.GetBody().GetStringValue()
		if strings.HasPrefix(body, "iroh: ") && strings.HasSuffix(body, " a handshake") {
			whole = true
		}
	}
	if !whole {
		t.Error("the line from a logger of its own was not exported whole")
	}
}

// The header taken off an exported log.Printf line is the one the log
// package's prefix and flags write, and a line without it is kept whole.
func TestPrintWriterMessageTakesOffTheLogHeader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix string
		flags  int
		line   string
		want   string
	}{
		{name: "no header", line: "hello", want: "hello"},
		{name: "date and time", flags: log.LstdFlags, line: "2026/12/19 12:00:00 hello", want: "hello"},
		{name: "microseconds", flags: log.Ltime | log.Lmicroseconds, line: "12:00:00.123456 hello", want: "hello"},
		{name: "prefix", prefix: "srv: ", flags: log.LstdFlags, line: "srv: 2026/12/19 12:00:00 hello", want: "hello"},
		{name: "message prefix", prefix: "srv: ", flags: log.LstdFlags | log.Lmsgprefix, line: "2026/12/19 12:00:00 srv: hello", want: "hello"},
		{name: "another logger's line", flags: log.LstdFlags, line: "iroh: 12:00:00.123456 hello", want: "iroh: 12:00:00.123456 hello"},
		{name: "file name", flags: log.LstdFlags | log.Lshortfile, line: "2026/12/19 12:00:00 x.go:1: hello", want: "2026/12/19 12:00:00 x.go:1: hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &printWriter{prefix: tc.prefix, flags: tc.flags}
			if got := w.message(tc.line); got != tc.want {
				t.Errorf("message(%q) = %q, want %q", tc.line, got, tc.want)
			}
		})
	}
}

// OpenTelemetry's own errors, such as a failed export, reach the console with
// logOutput otlp, rather than going only to the collector that is failing.
func TestTelemetryLogsReportOpenTelemetryErrorsOnTheConsole(t *testing.T) {
	receiver := newOTLPLogReceiver(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)
	restoreGlobalTelemetry(t)
	restoreGlobalLogging(t)
	console := captureLog(t)

	shutdown, err := initTelemetry(context.Background(), TelemetryOptions{LogsEnabled: true, LogOutput: config.LogOutputOTLP})
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	otel.Handle(errors.New("export failed: collector unreachable"))
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if got := console.String(); got != "opentelemetry: export failed: collector unreachable\n" {
		t.Fatalf("console = %q, want the OpenTelemetry error", got)
	}
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if receiver.record("export failed: collector unreachable") != nil {
		t.Error("an OpenTelemetry error was exported to the collector")
	}

	otel.Handle(errors.New("after stopping"))
	if got := console.String(); !strings.HasSuffix(got, "after stopping\n") {
		t.Fatalf("after shutdown, console = %q, want OpenTelemetry errors logged as with nothing installed", got)
	}
}
