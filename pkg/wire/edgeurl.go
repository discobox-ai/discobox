package wire

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// A provider edge's credential can be part of the URL itself (disco-vm ADR
// 26-12-04-945): a signed URL, its token in the hostname, the path or the
// query. Its holder keeps the URL to itself (ADR 26-12-10-098 §2): callers
// address a stand-in, and the transport alone sends each request to the URL
// (ToEdgeURL), and takes the URL back out of what it returns (HideEdgeURL).

// ToEdgeURL points req, a request to some stand-in for a provider edge, at
// edge, a URL whose credential is in the URL itself: edge's host as the
// request's and its Host, edge's path before the request's, and edge's query
// before the request's own. The scheme is left: a caller whose dial is its
// own (TLS made under a plain http request) keeps it. req is changed in
// place, so clone it first.
func ToEdgeURL(req *http.Request, edge *url.URL) {
	req.URL.Host = edge.Host
	req.Host = edge.Host
	if prefix := strings.TrimSuffix(edge.Path, "/"); prefix != "" {
		// Both halves as they were escaped, so RawPath stays the escaping
		// of Path and neither half's is lost.
		escaped := strings.TrimSuffix(edge.EscapedPath(), "/") + req.URL.EscapedPath()
		req.URL.Path = prefix + req.URL.Path
		req.URL.RawPath = ""
		if escaped != req.URL.EscapedPath() {
			req.URL.RawPath = escaped
		}
	}
	switch {
	case edge.RawQuery == "":
	case req.URL.RawQuery == "":
		req.URL.RawQuery = edge.RawQuery
	default:
		req.URL.RawQuery = edge.RawQuery + "&" + req.URL.RawQuery
	}
}

// HideEdgeURL is err with edge's host, and then token wherever else it is,
// replaced in its text: by standIn's host, and by a mark. An error net or
// net/http builds names the host it dialed (a lookup that failed, a
// certificate for another name), and a signed URL's host can hold the
// token. err stays in the chain, so errors.Is and errors.As still see what
// it is, and it answers Timeout and Temporary as err does: url.Error asks
// those of the error it holds alone, not of its chain, and a caller that
// tells a timeout from a refusal asks them. Nil is nil.
func HideEdgeURL(err error, edge *url.URL, token, standIn string) error {
	if err == nil {
		return nil
	}
	return hiddenEdgeURL{err: err, edge: edge, token: token, standIn: standIn}
}

type hiddenEdgeURL struct {
	err     error
	edge    *url.URL
	token   string
	standIn string
}

func (e hiddenEdgeURL) Error() string {
	text := e.err.Error()
	standIn := e.standIn
	if u, err := url.Parse(e.standIn); err == nil && u.Host != "" {
		standIn = u.Host
	}
	for _, host := range []string{e.edge.Host, e.edge.Hostname()} {
		if host != "" {
			text = strings.ReplaceAll(text, host, standIn)
		}
	}
	if e.token != "" {
		text = strings.ReplaceAll(text, e.token, "[edge token]")
	}
	return text
}

func (e hiddenEdgeURL) Unwrap() error { return e.err }

// Timeout is err's, where err says.
func (e hiddenEdgeURL) Timeout() bool {
	var timeout interface{ Timeout() bool }
	return errors.As(e.err, &timeout) && timeout.Timeout()
}

// Temporary is err's, where err says.
func (e hiddenEdgeURL) Temporary() bool {
	var temporary interface{ Temporary() bool }
	return errors.As(e.err, &temporary) && temporary.Temporary()
}
