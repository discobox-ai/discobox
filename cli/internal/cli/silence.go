package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// silenceLimit cancels a context once a server has sent nothing for a while.
// Response headers and every piece of a response body start the wait again, so
// a large answer on a slow link is read to its end however long it takes. The
// time spent looking the server up and connecting counts as silence.
type silenceLimit struct {
	limit time.Duration
	timer *time.Timer
}

type silenceLimitKey struct{}

// withSilenceLimit is ctx canceled with a serverSilent once limit has passed
// without the server a request under it was sent to sending anything.
// silenceTransport is what tells the limit that something arrived.
func withSilenceLimit(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	s := &silenceLimit{
		limit: limit,
		timer: time.AfterFunc(limit, func() { cancel(serverSilent(limit)) }),
	}
	return context.WithValue(ctx, silenceLimitKey{}, s), func() {
		s.timer.Stop()
		cancel(nil)
	}
}

// serverSilent is why a silenceLimit canceled a request. It is a deadline this
// CLI set for itself, and says so to whoever asks (unreachableServer).
type serverSilent time.Duration

func (e serverSilent) Error() string {
	return fmt.Sprintf("nothing arrived for %s", time.Duration(e))
}

func (e serverSilent) Timeout() bool { return true }

func (e serverSilent) Is(target error) bool { return target == context.DeadlineExceeded }

// silenceOr is err, or the serverSilent behind it when ctx was canceled by its
// silenceLimit: a transport may report only that the context was canceled, which
// reads as an interrupt.
func silenceOr(ctx context.Context, err error) error {
	var silent, said serverSilent
	if err == nil || !errors.As(context.Cause(ctx), &silent) || errors.As(err, &said) {
		return err
	}
	return silent
}

// silenceTransport reports what a server sends to the silenceLimit on the
// request's context. A request without one passes through untouched, its body
// unwrapped.
type silenceTransport struct {
	base http.RoundTripper
}

func (t silenceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	limit, ok := req.Context().Value(silenceLimitKey{}).(*silenceLimit)
	if !ok {
		return base.RoundTrip(req)
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		return nil, silenceOr(req.Context(), err)
	}
	limit.timer.Reset(limit.limit)
	resp.Body = &silenceBody{
		Closer: resp.Body,
		reader: &idleReader{r: resp.Body, idle: limit.limit, timer: limit.timer},
		ctx:    req.Context(),
	}
	return resp, nil
}

// silenceBody is a response body read through idleReader, which starts the
// limit's timer again, with a read the limit cut off saying so.
type silenceBody struct {
	io.Closer
	reader *idleReader
	ctx    context.Context
}

func (b *silenceBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = silenceOr(b.ctx, err)
	}
	return n, err
}
