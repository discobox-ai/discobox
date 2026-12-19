package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	otellog "go.opentelemetry.io/otel/log"

	"github.com/discobox-ai/discobox/server/internal/config"
)

// logScope is the instrumentation scope the server's log records carry.
const logScope = "github.com/discobox-ai/discobox/server"

// installLogOutput makes the process's default slog logger, and the log
// package's default logger with it, write to what output names: the console,
// the OTLP logger provider, or both. It returns what puts the console back.
//
// The console is the writer, prefix and flags the log package had before, so
// a console line reads as it did with nothing installed: a log.Printf line is
// the message after the time, and an slog record is the level, the message and
// its attributes after the time, the format slog's own default handler writes.
//
// log.Printf gets a writer of its own rather than the bridge slog.SetDefault
// puts in. That bridge turns the log package's flags off, so its records reach
// the console without a time, and it would put the level in front of every
// log.Printf line. The log package keeps its flags, and the writer passes each
// line to the console as it is written. That matters beyond log.Printf: a
// logger of its own built on log.Writer(), such as iroh's
// (endpoint.SetIrohLogging), reaches the console as it did, rather than with
// a second time in front of its own. A log.Printf record has no context, so it
// carries no trace or span ID; a record logged with a request's context does.
//
// OpenTelemetry's own errors, such as a failed export, go to the console
// whatever output says. Its default handler is log.Print, which would send
// them through the writer here, and with output otlp only to the collector
// that is failing.
//
// Records below Info are dropped on both outputs, as slog's default handler
// drops them.
func installLogOutput(provider otellog.LoggerProvider, output string) (restore func()) {
	writer, prefix, flags := log.Writer(), log.Prefix(), log.Flags()
	previous := slog.Default()
	consoleLogger := log.New(writer, prefix, flags)

	exported := otelslog.NewHandler(logScope, otelslog.WithLoggerProvider(provider))
	var handlers []slog.Handler
	toConsole := output != config.LogOutputOTLP
	toOTLP := output != config.LogOutputConsole
	if toConsole {
		handlers = append(handlers, newConsoleHandler(consoleLogger))
	}
	if toOTLP {
		handlers = append(handlers, exported)
	}
	slog.SetDefault(slog.New(levelFloor{Handler: slog.NewMultiHandler(handlers...), floor: slog.LevelInfo}))

	// After SetDefault, which points the log package at its own bridge and
	// turns its flags off.
	log.SetFlags(flags)
	pw := &printWriter{console: writer, toConsole: toConsole, exported: exported, toOTLP: toOTLP, prefix: prefix, flags: flags}
	log.SetOutput(pw)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		consoleLogger.Print("opentelemetry: ", err)
	}))

	return func() {
		// A logger of its own that took log.Writer() while this was installed,
		// iroh's among them, keeps writing here: from now on that reaches the
		// console alone, not a provider that is shutting down.
		pw.stopped.Store(true)
		// The log package first: slog.SetDefault with slog's own default
		// handler leaves the log package as it finds it.
		log.SetOutput(writer)
		log.SetFlags(flags)
		slog.SetDefault(previous)
		// What the SDK does with no handler set; it has no way back to that.
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) { log.Print(err) }))
	}
}

// printWriter takes the log package's output, one Write a line, and passes
// each line to the console as it was written, and to the OTLP handler as an
// Info record without the time and prefix the log package put in front. Once
// stopped, it passes every line to the console alone.
type printWriter struct {
	stopped   atomic.Bool
	console   io.Writer
	toConsole bool
	exported  slog.Handler
	toOTLP    bool
	prefix    string
	flags     int
}

func (w *printWriter) Write(p []byte) (int, error) {
	if w.stopped.Load() {
		return w.console.Write(p)
	}
	var errs []error
	if w.toConsole {
		_, err := w.console.Write(p)
		errs = append(errs, err)
	}
	if w.toOTLP {
		message := w.message(string(bytes.TrimSuffix(p, []byte{'\n'})))
		errs = append(errs, w.exported.Handle(context.Background(), slog.NewRecord(time.Now(), slog.LevelInfo, message, 0)))
	}
	return len(p), errors.Join(errs...)
}

// message takes off the header the log package writes before a message: its
// prefix, and the date and time its flags ask for. A line that does not start
// with that header, one a logger of its own wrote through log.Writer(), is
// kept whole. With a file name in the header the line is kept whole too: its
// length cannot be known without parsing it, and the server sets no such flag.
func (w *printWriter) message(line string) string {
	if w.flags&(log.Lshortfile|log.Llongfile) != 0 {
		return line
	}
	rest := line
	msgPrefix := w.flags&log.Lmsgprefix != 0
	if !msgPrefix {
		if !strings.HasPrefix(rest, w.prefix) {
			return line
		}
		rest = rest[len(w.prefix):]
	}
	var layout string
	if w.flags&log.Ldate != 0 {
		layout += "2006/01/02 "
	}
	if w.flags&(log.Ltime|log.Lmicroseconds) != 0 {
		layout += "15:04:05"
		if w.flags&log.Lmicroseconds != 0 {
			layout += ".000000"
		}
		layout += " "
	}
	if layout != "" {
		if len(rest) < len(layout) {
			return line
		}
		if _, err := time.Parse(layout, rest[:len(layout)]); err != nil {
			return line
		}
		rest = rest[len(layout):]
	}
	if msgPrefix {
		if !strings.HasPrefix(rest, w.prefix) {
			return line
		}
		rest = rest[len(w.prefix):]
	}
	return rest
}

// consoleHandler writes a record as slog's default handler does: the level,
// the message, then the attributes in slog's text format, through a log.Logger
// that adds the time. The attributes are rendered by a TextHandler with the
// built-in keys taken out, so quoting and groups match slog's own.
type consoleHandler struct {
	logger *log.Logger
	attrs  slog.Handler
	buf    *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func newConsoleHandler(logger *log.Logger) *consoleHandler {
	buf := &lockedBuffer{}
	return &consoleHandler{
		logger: logger,
		buf:    buf,
		attrs: slog.NewTextHandler(&buf.Buffer, &slog.HandlerOptions{
			Level: slog.LevelDebug,
			ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
				if len(groups) == 0 && (a.Key == slog.TimeKey || a.Key == slog.LevelKey || a.Key == slog.MessageKey) {
					return slog.Attr{}
				}
				return a
			},
		}),
	}
}

func (h *consoleHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *consoleHandler) Handle(ctx context.Context, r slog.Record) error {
	h.buf.mu.Lock()
	h.buf.Reset()
	err := h.attrs.Handle(ctx, r)
	attrs := bytes.TrimSuffix(h.buf.Bytes(), []byte{'\n'})
	line := r.Level.String() + " " + r.Message
	if len(attrs) > 0 {
		line += " " + string(attrs)
	}
	h.buf.mu.Unlock()
	if err != nil {
		return err
	}
	return h.logger.Output(0, line)
}

func (h *consoleHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &consoleHandler{logger: h.logger, attrs: h.attrs.WithAttrs(attrs), buf: h.buf}
}

func (h *consoleHandler) WithGroup(name string) slog.Handler {
	return &consoleHandler{logger: h.logger, attrs: h.attrs.WithGroup(name), buf: h.buf}
}

// levelFloor drops records below floor.
type levelFloor struct {
	slog.Handler
	floor slog.Level
}

func (l levelFloor) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= l.floor && l.Handler.Enabled(ctx, level)
}

func (l levelFloor) WithAttrs(attrs []slog.Attr) slog.Handler {
	return levelFloor{Handler: l.Handler.WithAttrs(attrs), floor: l.floor}
}

func (l levelFloor) WithGroup(name string) slog.Handler {
	return levelFloor{Handler: l.Handler.WithGroup(name), floor: l.floor}
}

var _ io.Writer = (*printWriter)(nil)
