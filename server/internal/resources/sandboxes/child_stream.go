package sandboxes

import (
	"context"
	"io"
	"net/http"
	"sync"

	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// childTransport holds every child request open in the service's childHolds
// before forwarding it, which rechecks it against committed primary-database
// notifications, at once and until it ends. A lost notification channel fails
// closed, including across server instances.
type childTransport struct {
	base      http.RoundTripper
	service   *Service
	principal auth.Principal
	target    string
	write     bool
}

func (t *childTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	authority := store.ChildAuthority{ProjectID: t.principal.ProjectID, CallerID: t.principal.SandboxID, TargetID: t.target, Write: t.write}
	version, err := t.service.store.ChildAuthorityVersion(r.Context(), authority.ProjectID, authority.CallerID, authority.TargetID, authority.Write)
	if err != nil {
		return nil, err
	}
	if _, err := (auth.SandboxRoleAuthorizer{Store: t.service.store}).AuthorizeChild(r.Context(), t.principal, t.target, t.write, r.Method+" "+r.URL.Path); err != nil {
		return nil, err
	}
	// The version was read before the authority was checked, so the recheck
	// sees a change that falls between that check and this hold.
	ctx, release := t.service.childHolds.Hold(r.Context(), childHold{authority: authority, version: version})
	life := &childLifetime{release: release, request: r.Body}
	context.AfterFunc(ctx, life.close)
	t.service.childHolds.Recheck()
	resp, err := t.base.RoundTrip(r.WithContext(ctx))
	if err != nil {
		life.close()
		return nil, err
	}
	life.mu.Lock()
	life.response = resp.Body
	closed := life.closed
	life.mu.Unlock()
	if closed {
		resp.Body.Close()
	}
	if rw, ok := resp.Body.(io.ReadWriteCloser); ok && resp.StatusCode == http.StatusSwitchingProtocols {
		resp.Body = &childDuplex{rw, life}
	} else {
		resp.Body = &childBody{resp.Body, life}
	}
	return resp, nil
}

type childLifetime struct {
	mu                sync.Mutex
	closed            bool
	release           func()
	request, response io.Closer
}

func (l *childLifetime) close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	request, response := l.request, l.response
	l.mu.Unlock()
	l.release()
	if request != nil {
		request.Close()
	}
	if response != nil {
		response.Close()
	}
}

type childBody struct {
	io.ReadCloser
	life *childLifetime
}

func (b *childBody) Close() error { b.life.close(); return nil }

type childDuplex struct {
	io.ReadWriteCloser
	life *childLifetime
}

func (b *childDuplex) Close() error { b.life.close(); return nil }
