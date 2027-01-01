package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/pooloutbound"

	"golang.org/x/net/http/httpproxy"
)

// UpstreamProxyEnvVars are the environment variables an upstream proxy address
// is read from, in precedence order. They are the standard names because the
// process that sets them is not this one: when a pool proxy runs inside a
// Discobox sandbox, the sandbox's own runc wrapper injects exactly these into
// the container, and the proxy is simply another client of them.
var UpstreamProxyEnvVars = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"}

// upstreamProxyURL resolves the proxy this proxy must forward through, or nil
// when it should reach origins directly.
//
// A pool proxy normally has direct egress and needs none of this. It matters
// when a pool runs *inside* a sandbox — the nested case — because a sandbox has
// no route off-box by design: every origin dial fails there, so the inner proxy
// has to hand its traffic to the outer one. A sandbox can resolve names through
// its pool's DNS forwarder, but resolving is not reaching.
func upstreamProxyURL(cfg Config) (*url.URL, error) {
	raw := strings.TrimSpace(cfg.UpstreamProxy)
	if raw == "" {
		for _, name := range UpstreamProxyEnvVars {
			if v := strings.TrimSpace(os.Getenv(name)); v != "" {
				raw = v
				break
			}
		}
	}
	if raw == "" {
		return nil, nil
	}
	// A bare host:port is a proxy address, not a URL; http is the only scheme
	// a forward proxy's own listener speaks here.
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse upstream proxy: invalid URL")
	}
	if u.Host == "" {
		return nil, fmt.Errorf("upstream proxy names no host")
	}
	return u, nil
}

// upstreamNoProxy returns the exemption list applied to the upstream.
func upstreamNoProxy(cfg Config) string {
	if v := strings.TrimSpace(cfg.UpstreamNoProxy); v != "" {
		return v
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

// upstreamRoute is how this proxy's own connections leave: through HTTP for a
// plain HTTP destination and HTTPS for one over TLS, each nil for direct, and
// direct for whatever NoProxy names.
type upstreamRoute struct {
	http, https *url.URL
	noProxy     string
}

func (r upstreamRoute) direct() bool { return r.http == nil && r.https == nil }

// proxyFunc is the upstream each URL goes through, nil for direct. httpproxy
// implements the same NO_PROXY matching as the standard library (suffix, CIDR,
// port-specific, "*"), so exemptions behave the way every other tool in a
// sandbox already expects.
func (r upstreamRoute) proxyFunc() func(*url.URL) (*url.URL, error) {
	return (&httpproxy.Config{
		HTTPProxy:  proxyURLString(r.http),
		HTTPSProxy: proxyURLString(r.https),
		NoProxy:    r.noProxy,
	}).ProxyFunc()
}

// redact keeps the upstreams' credentials out of an error.
func (r upstreamRoute) redact(err error) error {
	return (pooloutbound.Resolved{HTTP: proxyURLString(r.http), HTTPS: proxyURLString(r.https)}).RedactError(err)
}

// resolveUpstream is the route cfg names: the server's own (Outbound), else
// UpstreamProxy, else what the process's environment says.
func resolveUpstream(cfg Config) (upstreamRoute, error) {
	var route upstreamRoute
	if cfg.Outbound == nil && cfg.UpstreamProxy != "" {
		upstream, err := upstreamProxyURL(cfg)
		if err != nil {
			return route, err
		}
		return upstreamRoute{http: upstream, https: upstream, noProxy: upstreamNoProxy(cfg)}, nil
	}
	outbound := cfg.Outbound
	if outbound == nil {
		inherited, err := pooloutbound.Resolve(pooloutbound.Intent{Mode: "inherit"}, os.LookupEnv)
		if err != nil {
			return route, err
		}
		// Standalone consumes the host route itself rather than delivering
		// the logical endpoint into a backend's container or guest.
		if inherited, err = inherited.ResolveLocalForwarder(); err != nil {
			return route, err
		}
		if cfg.UpstreamNoProxy != "" {
			inherited.NoProxy = cfg.UpstreamNoProxy
		}
		outbound = &inherited
	}
	for _, endpoint := range []struct {
		raw  string
		into **url.URL
	}{{outbound.HTTP, &route.http}, {outbound.HTTPS, &route.https}} {
		if err := pooloutbound.ValidateEndpoint(endpoint.raw); err != nil {
			return route, err
		}
		if endpoint.raw != "" {
			*endpoint.into, _ = url.Parse(endpoint.raw)
		}
	}
	route.noProxy = outbound.NoProxy
	return route, nil
}

// applyUpstreamProxy routes this proxy's own outbound traffic through upstream.
//
// Both hooks are needed and they cover different paths:
//
//   - Transport.Proxy carries plain HTTP, and the re-issued request of every
//     MITM'd HTTPS connection. That is the path that actually fails in a
//     sandbox, because after terminating TLS the proxy dials the origin itself.
//   - ConnectDial carries CONNECT tunnels that are *not* MITM'd, where the
//     proxy never sees inside and only splices bytes.
//
// Setting only the first leaves passthrough CONNECT broken; setting only the
// second leaves everything inspected broken.
//
// Exemptions are honored on both. Routing unconditionally (http.ProxyURL) is
// wrong even when an upstream exists: a pool proxy reaches its own control
// plane and loopback services directly, and forcing those through an upstream
// breaks them.
func applyUpstreamProxy(h *httpProxy, route upstreamRoute) {
	if route.direct() {
		return
	}
	if h.proxy.Tr == nil {
		h.proxy.Tr = &http.Transport{}
	}
	h.proxy.Tr.Proxy = h.destinations.through(route)
	proxyFunc := route.proxyFunc()
	h.dialUpstream = func(ctx context.Context, addr string) (net.Conn, bool, error) {
		if route.https == nil || exempt(proxyFunc, addr) {
			return nil, false, nil
		}
		if err := h.destinations.refuseNamed(ctx, addr); err != nil {
			return nil, true, err
		}
		conn, err := h.connectUpstream(ctx, route.https, addr)
		return conn, true, route.redact(err)
	}
	h.proxy.ConnectDial = func(network, addr string) (net.Conn, error) {
		// goproxy's ConnectDial carries no context, and the tunnel it dials
		// lives as long as the CONNECT itself, so there is nothing narrower
		// than Background to hand the dialer.
		return h.dialTunnel(context.Background(), network, addr)
	}
}

// through is a transport's Proxy function for route, holding what an upstream
// is asked for to the destination rules.
//
// The upstream proxy is this proxy's own hop, which the dialer lets through
// even on loopback; the destinations behind it are resolved there, and
// refuseNamed is what this proxy can hold them to.
func (d *destinationDialer) through(route upstreamRoute) func(*http.Request) (*url.URL, error) {
	if route.http != nil {
		d.via = proxyDialAddress(route.http)
	}
	if route.https != nil {
		d.httpsVia = proxyDialAddress(route.https)
	}
	proxyFunc := route.proxyFunc()
	return func(req *http.Request) (*url.URL, error) {
		via, err := proxyFunc(req.URL)
		if err != nil {
			return nil, err
		}
		if via == nil {
			return nil, d.refuseHop(proxyDialAddress(req.URL))
		}
		// A plain HTTP request is sent to the upstream naming req.Host, which
		// inside a CONNECT tunnel may carry another port than the URL's.
		named := []string{proxyDialAddress(req.URL)}
		if req.URL.Scheme == "http" && req.Host != "" {
			named = append(named, proxyDialAddress(&url.URL{Scheme: req.URL.Scheme, Host: req.Host}))
		}
		for _, addr := range named {
			if err := d.refuseNamed(req.Context(), addr); err != nil {
				return nil, err
			}
		}
		return via, nil
	}
}

func (h *httpProxy) connectUpstream(ctx context.Context, upstream *url.URL, dest string) (_ net.Conn, resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	hop, err := h.destinations.DialContext(ctx, "tcp", proxyDialAddress(upstream))
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			_ = hop.Close()
		}
	}()
	deadline, _ := ctx.Deadline()
	if err := hop.SetDeadline(deadline); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = hop.Close() })
	defer stop()
	conn := hop
	if upstream.Scheme == "https" {
		secured := tls.Client(hop, &tls.Config{ServerName: upstream.Hostname(), MinVersion: tls.VersionTLS12})
		if err := secured.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		conn = secured
	}
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: dest},
		Host:   dest,
		Header: make(http.Header),
	}
	if upstream.User != nil {
		password, _ := upstream.User.Password()
		token := base64.StdEncoding.EncodeToString([]byte(upstream.User.Username() + ":" + password))
		req.Header.Set("Proxy-Authorization", "Basic "+token)
	}
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = conn.Close()
		_ = resp.Body.Close()
		return nil, fmt.Errorf("upstream CONNECT refused: %s %s", resp.Status, strings.TrimSpace(string(body)))
	}
	if !stop() || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	peeked := &peekedConn{Conn: conn, reader: reader}
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		return halfClosablePeekedConn{peekedConn: peeked, half: half}, nil
	}
	return peeked, nil
}

// halfClosablePeekedConn is the tunnel an upstream CONNECT opened over a
// connection that can half-close. The relays decide by CloseWrite whether to
// half-close or close (proxy/REVIEW.md), so the wrapper has it exactly when
// what it wraps does.
type halfClosablePeekedConn struct {
	*peekedConn
	half interface{ CloseWrite() error }
}

func (c halfClosablePeekedConn) CloseWrite() error { return c.half.CloseWrite() }

// exempt reports whether a CONNECT target bypasses the upstream. The address is
// host:port, so it is lifted to a URL for the same matcher the transport uses,
// keeping one definition of "exempt" for both paths.
func exempt(proxyFunc func(*url.URL) (*url.URL, error), addr string) bool {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	target := &url.URL{Scheme: "https", Host: addr}
	if host == addr {
		target.Host = net.JoinHostPort(addr, "443")
	}
	u, err := proxyFunc(target)
	return err == nil && u == nil
}

func proxyURLString(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.String()
}
