// Package callbudget carries how long the control plane will wait for a pool
// agent's answer, so the agent stops waiting at the same point even where
// the server going away never reaches it (ADR 26-12-05-248 §3).
//
// The server marks a call's context with Tell once it has armed the call's
// deadline, and its HTTP client sends the time left on that deadline in
// Header with each request (Set). The agent runs the request's handler under
// that budget, less a margin (Middleware), so a wait for a sandbox's power
// lock that the server has given up on ends on the agent too, before the
// server's retry can arrive, and a call left queued cannot run after it.
//
// The budget is relative, measured from when the agent reads the request, so
// the two hosts' clocks never meet. A request an edge delays before handing
// it to the agent starts its budget late; that is the one case the margin
// does not cover.
package callbudget

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// Header is the request header carrying the budget, in whole milliseconds.
const Header = "X-Discobox-Call-Budget-Ms"

// maxMargin is the most the agent takes off a budget. A tenth of the budget
// is taken off a shorter one.
const maxMargin = 5 * time.Second

// ErrSpent is the cause the agent ends a request's context with when its
// budget runs out: the server has stopped waiting for this answer.
var ErrSpent = errors.New("the control plane's wait for this call is over")

type tellKey struct{}

// Tell marks ctx so that a request sent under it carries the time left on
// its deadline. Only a call the server has bounded for the agent to follow is
// marked: a create, which the agent goes on with past any one wait, is not.
func Tell(ctx context.Context) context.Context {
	return context.WithValue(ctx, tellKey{}, true)
}

// Set writes Header on req from its context: the time left on the context's
// deadline, when the context was marked with Tell and has one left. Any
// other request is left without it, and a header already there is removed.
func Set(req *http.Request) {
	req.Header.Del(Header)
	ctx := req.Context()
	if told, _ := ctx.Value(tellKey{}).(bool); !told {
		return
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return
	}
	if left := time.Until(deadline).Milliseconds(); left > 0 {
		req.Header.Set(Header, strconv.FormatInt(left, 10))
	}
}

// Middleware runs each request that carries Header under the budget it
// names, less a margin, ended with ErrSpent as its cause. A request without
// it, or with a value that is not a positive whole number, is served as it
// came: an older server sends none.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		budget, ok := Budget(r.Header.Get(Header))
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithTimeoutCause(r.Context(), budget, ErrSpent)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Budget is how long the agent serves a request whose Header is value: the
// budget it names less a margin, a tenth of it up to maxMargin. ok is false
// for a value that names no positive budget.
func Budget(value string) (time.Duration, bool) {
	ms, err := strconv.ParseInt(value, 10, 64)
	if err != nil || ms <= 0 {
		return 0, false
	}
	budget := time.Duration(ms) * time.Millisecond
	return budget - min(budget/10, maxMargin), true
}
