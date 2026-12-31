package proxy

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"time"

	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/proxy/egress"
)

// ExportRoute is how a pool's own processes reach a telemetry collector.
type ExportRoute struct {
	// Outbound is the pool's outbound route, as Config.Outbound is the
	// proxy's; nil is what the process's environment says.
	Outbound *pooloutbound.Resolved
	// Destinations limits the collector's address as it limits the pool's
	// sandboxes.
	Destinations egress.Destinations
	// AllowLoopbackDestinations is Config.AllowLoopbackDestinations: only
	// tests set it.
	AllowLoopbackDestinations bool
}

// NewExportClient returns a client that reaches only what the pool's sandboxes
// may: through the same dialer their requests leave by, which decides on the
// address it connects to and refuses the pool's loopback, link-local and
// metadata addresses, and through the same outbound proxy. It trusts the
// outbound route's CA certificates beside the system's, and follows no
// redirect, which would resend a request's headers to another host.
func NewExportClient(route ExportRoute) (*http.Client, error) {
	upstream, err := resolveUpstream(Config{Outbound: route.Outbound})
	if err != nil {
		return nil, err
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if route.Outbound != nil && route.Outbound.CAPEM != "" && !roots.AppendCertsFromPEM([]byte(route.Outbound.CAPEM)) {
		return nil, errors.New("the pool's outbound CA certificates do not parse")
	}
	dialer := &destinationDialer{allowLoopback: route.AllowLoopbackDestinations}
	dialer.rule.Store(&route.Destinations)
	return &http.Client{
		Transport: exportTransport{
			Transport: &http.Transport{
				Proxy:                  dialer.through(upstream),
				DialContext:            dialer.DialContext,
				TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
				ForceAttemptHTTP2:      true,
				TLSHandshakeTimeout:    10 * time.Second,
				IdleConnTimeout:        90 * time.Second,
				MaxIdleConns:           2,
				MaxResponseHeaderBytes: maxResponseHeaderBytes,
			},
			route: upstream,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// exportTransport keeps the outbound proxy's credentials out of its errors,
// which are logged.
type exportTransport struct {
	*http.Transport
	route upstreamRoute
}

func (t exportTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.Transport.RoundTrip(req)
	if err != nil {
		return nil, t.route.redact(err)
	}
	return resp, nil
}
