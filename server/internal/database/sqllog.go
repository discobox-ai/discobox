package database

import (
	"context"
	"io"
	"log"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// slowSQL is how long a statement runs before it is logged.
const slowSQL = 200 * time.Millisecond

// A statement's bound values are whatever its row holds, a private key or a
// secret among them, and with no encryption provider a sealed value is only
// base64 of the plaintext. So no log line of this process carries one.
//
// GORM logs Scan through logger.Recorder, which renders the statement by the
// process-wide RecorderParamsFilter rather than by the logger's
// ParameterizedQueries, and hands the logger the finished text. Its default
// keeps the values; this one drops them. It is set once, here, before any
// handle exists: assigning it later would race the statements already running.
func init() {
	logger.RecorderParamsFilter = func(_ context.Context, sql string, _ ...any) (string, []any) {
		return sql, nil
	}
}

// newSQLLogger is the logger of every handle New opens. It logs a slow or
// failed statement with its placeholders and never its bound values, and it
// does not count a statement whose context ended as failed.
func newSQLLogger(w io.Writer, slow time.Duration) logger.Interface {
	return sqlLogger{logger.New(callerWriter{log.New(w, "\r\n", log.LstdFlags)}, logger.Config{
		SlowThreshold:             slow,
		LogLevel:                  logger.Warn,
		IgnoreRecordNotFoundError: true,
		Colorful:                  true,
		ParameterizedQueries:      true,
	})}
}

// sqlLogger is GORM's logger, except that a statement whose context ended is
// not logged as an error. Its caller canceled it or let its deadline pass, so
// the statement did not fail: a client hanging up on a listing is not a
// database fault. SQLite reports a statement interrupted while it runs as
// "interrupted (9)", which does not wrap ctx.Err(), so the context is what
// decides, whatever the driver returned. A canceled statement that was already
// slow is still logged as slow.
type sqlLogger struct {
	logger.Interface
}

func (l sqlLogger) LogMode(level logger.LogLevel) logger.Interface {
	return sqlLogger{l.Interface.LogMode(level)}
}

func (l sqlLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if err != nil && ctx.Err() != nil {
		err = nil
	}
	l.Interface.Trace(ctx, begin, fc, err)
}

// ParamsFilter is GORM's logger's, which drops the bound values
// (ParameterizedQueries). GORM finds it on the handle's logger by type
// assertion, so the wrapper has to forward it. A logger without one gets no
// values either.
func (l sqlLogger) ParamsFilter(ctx context.Context, sql string, params ...any) (string, []any) {
	if filter, ok := l.Interface.(gorm.ParamsFilter); ok {
		return filter.ParamsFilter(ctx, sql, params...)
	}
	return sql, nil
}

// callerWriter writes GORM's log lines with the line that ran the statement.
// Every line GORM's logger writes starts with the source line it found: the
// first frame outside gorm.io. Under sqlLogger that is sqlLogger itself, so
// callerWriter replaces it with the first frame outside both.
type callerWriter struct {
	*log.Logger
}

func (w callerWriter) Printf(format string, args ...any) {
	if len(args) > 0 {
		if _, ok := args[0].(string); ok {
			args[0] = statementCaller()
		}
	}
	w.Logger.Printf(format, args...)
}

// sqlLogPackage prefixes the functions of this package, sqlLogger's and
// callerWriter's among them.
var sqlLogPackage = reflect.TypeFor[sqlLogger]().PkgPath() + "."

// statementCaller is the file and line of the first frame that is neither
// GORM's (gorm.io, which its drivers share) nor this file's logger.
func statementCaller() string {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	for {
		frame, more := frames.Next()
		if !strings.HasPrefix(frame.Function, "gorm.io/") && !isSQLLogFrame(frame.Function) {
			return frame.File + ":" + strconv.Itoa(frame.Line)
		}
		if !more {
			return ""
		}
	}
}

func isSQLLogFrame(function string) bool {
	name, ok := strings.CutPrefix(function, sqlLogPackage)
	if !ok {
		return false
	}
	for _, receiver := range []string{"sqlLogger.", "(*sqlLogger).", "callerWriter.", "(*callerWriter)."} {
		if strings.HasPrefix(name, receiver) {
			return true
		}
	}
	return false
}
