package proxyagent

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/proxy"
	"github.com/discobox-ai/discobox/proxy/bridge"
)

// A box's source is pulled through the pool's proxy, as the box, when one of
// its bindings is a git route binding for the source's remote (ADR
// 26-12-21-520 §2). The pool agent never holds the binding's value: Git sends
// the box's sentinel as its password, and the proxy decides and swaps it as
// it would for a request from the box itself.

// GitRouteBinding is one binding of a box whose routes, as the proxy holds
// them, allow a fetch of a remote through a route with a git=fetch block: the
// sentinel the box was given for it, and the binding it names.
type GitRouteBinding struct {
	Sentinel string
	Binding  sourcecache.Binding
}

// GitRouteBindings are the git route bindings of sandboxID for a fetch of
// remote, read from SecretsFile as the pool's proxy holds them, sorted by
// binding. A source has a bound pull when there is exactly one (§2), and is
// not pulled when there are more (§3).
func GitRouteBindings(root layout.Root, projectID, poolID, sandboxID string, remote *url.URL) ([]GitRouteBinding, error) {
	doc, _, err := readSecretsDoc(root.ProxySecretsFile(projectID, poolID))
	if err != nil {
		return nil, err
	}
	return gitRouteBindings(doc, sandboxID, remote, time.Now()), nil
}

// gitRouteBindings is GitRouteBindings over one reading of SecretsFile. A
// sentinel qualifies when some live grant of it allows both of a fetch's
// requests in every one of its lists, and at least one of those lists allows
// both through its Git routes alone: the Git block is the opt-in, so a
// binding that reaches the forge only through plain host or path routes does
// not qualify. A raw binding's sentinel is never swapped, so it never does.
func gitRouteBindings(doc secretsDoc, sandboxID string, remote *url.URL, now time.Time) []GitRouteBinding {
	refs, pack := gitFetchRequests(remote)
	allows := func(lists [][]secretroute.Route) bool {
		ok, _ := secretroute.Decide(lists, refs)
		if ok {
			ok, _ = secretroute.Decide(lists, pack)
		}
		return ok
	}
	var out []GitRouteBinding
	for _, sentinel := range doc.Clients[sandboxID] {
		for _, grant := range doc.Routes[sandboxID][sentinel] {
			if !grant.Live(now) || len(grant.Lists) == 0 || !allows(grant.Lists) {
				continue
			}
			viaGit := slices.ContainsFunc(grant.Lists, func(list []secretroute.Route) bool {
				gitRoutes := slices.DeleteFunc(slices.Clone(list), func(route secretroute.Route) bool { return route.Git == nil })
				return len(gitRoutes) > 0 && allows([][]secretroute.Route{gitRoutes})
			})
			if !viaGit {
				continue
			}
			binding := sourcecache.Binding{ID: grant.Binding}
			for _, name := range slices.Sorted(maps.Keys(doc.Environment[sandboxID])) {
				if doc.Environment[sandboxID][name] == sentinel {
					binding.Env = append(binding.Env, name)
				}
			}
			out = append(out, GitRouteBinding{Sentinel: sentinel, Binding: binding})
			break
		}
	}
	slices.SortFunc(out, func(a, b GitRouteBinding) int {
		return strings.Compare(a.Binding.ID+"\x00"+strings.Join(a.Binding.Env, ","), b.Binding.ID+"\x00"+strings.Join(b.Binding.Env, ","))
	})
	return out
}

// gitFetchRequests are the two requests a Git fetch of remote over smart
// HTTP makes, as Git builds them from the remote's URL.
func gitFetchRequests(remote *url.URL) (refs, pack secretroute.Request) {
	base := "https://" + remote.Host + strings.TrimSuffix(remote.EscapedPath(), "/")
	refs = secretroute.Request{Method: http.MethodGet, Host: remote.Hostname(), URL: base + "/info/refs?service=git-upload-pack"}
	header := http.Header{}
	header.Set("Content-Type", "application/x-git-upload-pack-request")
	pack = secretroute.Request{Method: http.MethodPost, Host: remote.Hostname(), URL: base + "/git-upload-pack", Header: header, Body: func() ([]byte, bool) { return nil, true }}
	return refs, pack
}

// appliedSecretsFile is where the proxy unit writes the serial of the
// SecretsFile it last took up, whole: its sentinels and their routes.
func appliedSecretsFile(path string) string {
	return path + ".applied"
}

// markSecretsApplied records that the proxy took up doc (appliedSecretsFile).
// It records every document, a missing file's or an older pool agent's with
// serial 0 included, so a current proxy has a mark from its first load: a
// bound pull reads a missing mark as an older proxy that never writes one,
// and does not wait for it.
func markSecretsApplied(path string, doc secretsDoc) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	tmp := appliedSecretsFile(path) + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatUint(doc.Serial, 10)), 0o600); err == nil {
		err = os.Rename(tmp, appliedSecretsFile(path))
		if err == nil {
			return
		}
	}
	_ = os.Remove(tmp)
}

// appliedWait bounds how long a bound pull waits for the proxy to take up a
// box's policy.
const appliedWait = 30 * time.Second

// AwaitSecretsApplied waits until the pool's proxy has taken up SecretsFile
// as it stands now, or ctx ends, so a bound pull does not go out before the
// proxy holds the box's sentinel and its Git route.
//
// A current proxy marks every policy it takes up from its first load, so
// a missing mark is a proxy unit older than this agent, which runs beside it
// until the unit restarts and never writes one: the pull does not wait for
// it. It stops waiting after appliedWait. Either way the pull then goes
// ahead. That is safe: a proxy that knows the sentinel but holds no grant
// allowing the request refuses it, and one that does not know the sentinel
// sends it on as it is, which is worth nothing without the box's client
// certificate. The pull fails, and its failure names the binding.
func AwaitSecretsApplied(ctx context.Context, root layout.Root, projectID, poolID string) error {
	path := root.ProxySecretsFile(projectID, poolID)
	doc, _, err := readSecretsDoc(path)
	if err != nil {
		return err
	}
	if doc.Serial == 0 {
		return nil
	}
	deadline := time.Now().Add(appliedWait)
	for {
		data, err := os.ReadFile(appliedSecretsFile(path))
		if errors.Is(err, os.ErrNotExist) {
			slog.DebugContext(ctx, "the pool's proxy does not mark the policy it holds; a bound source pull does not wait for it")
			return nil
		}
		if err == nil {
			if applied, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64); err == nil && applied >= doc.Serial {
				return nil
			}
		}
		if time.Now().After(deadline) {
			slog.WarnContext(ctx, "the pool's proxy has not said it holds the policy a bound source pull needs; pulling anyway", "serial", doc.Serial)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// GitProxy is a pull's own way through the pool's proxy as one box: a
// loopback HTTP proxy that takes a CONNECT to the remote's host alone, from a
// caller holding its token, and carries it to the pool's proxy under the
// box's client certificate.
type GitProxy struct {
	// Route is what Git is given: the proxy's URL, with the token as its
	// credential, and a CA file of the pool proxy's MITM CA vouching for the
	// remote's host alone.
	Route    gitcache.ProxyRoute
	listener net.Listener
	dir      string
	wg       sync.WaitGroup
	mu       sync.Mutex
	open     map[net.Conn]struct{}
}

// OpenGitProxy opens a GitProxy for a fetch of remote as sandboxID. Close
// ends it and removes its CA file.
func OpenGitProxy(ctx context.Context, root layout.Root, projectID, poolID, sandboxID string, remote *url.URL) (*GitProxy, error) {
	return openGitProxy(ctx, root, projectID, poolID, sandboxID, remote, engineProxyURL)
}

// openGitProxy is OpenGitProxy reaching the pool's proxy at proxyURL, as
// newEngineSentinel is NewEngineSentinel.
func openGitProxy(ctx context.Context, root layout.Root, projectID, poolID, sandboxID string, remote *url.URL, proxyURL string) (*GitProxy, error) {
	if err := validateMaterialScope(projectID, poolID, sandboxID); err != nil {
		return nil, err
	}
	bundle, err := PrepareBundle(root, projectID, poolID)
	if err != nil {
		return nil, err
	}
	material, err := proxy.EnsureClientCertificate(bundle, sandboxID, PoolProxyURL, "", clientCertValidity, clientCertRenewBefore)
	if err != nil {
		return nil, fmt.Errorf("ensure sandbox proxy certificate: %w", err)
	}
	dialer, err := bridge.NewDialer(bridge.DialConfig{
		URL:            proxyURL,
		ServerName:     ServerName,
		MTLSCAPath:     material.MTLSCAPath,
		ClientCertPath: material.ClientCertPath,
		ClientKeyPath:  material.ClientKeyPath,
	})
	if err != nil {
		return nil, fmt.Errorf("the pool proxy's dialer: %w", err)
	}
	host := strings.ToLower(remote.Hostname())
	ca, err := bundle.ConstrainedMITMCA([]string{host})
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "discobox-git-pull-")
	if err != nil {
		return nil, err
	}
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	secret := make([]byte, 16)
	_, _ = rand.Read(secret)
	token := hex.EncodeToString(secret)
	port := remote.Port()
	if port == "" {
		port = "443"
	}
	g := &GitProxy{
		Route:    gitcache.ProxyRoute{URL: "http://pull:" + token + "@" + listener.Addr().String(), CAFile: caFile},
		listener: listener,
		dir:      dir,
		open:     map[net.Conn]struct{}{},
	}
	authorization := "Basic " + base64.StdEncoding.EncodeToString([]byte("pull:"+token))
	go g.serve(ctx, dialer, net.JoinHostPort(host, port), authorization)
	return g, nil
}

// Close stops the proxy, closes the connections it carries and waits for
// them, and removes its CA file.
func (g *GitProxy) Close() {
	_ = g.listener.Close()
	g.mu.Lock()
	for conn := range g.open {
		_ = conn.Close()
	}
	g.mu.Unlock()
	g.wg.Wait()
	_ = os.RemoveAll(g.dir)
}

func (g *GitProxy) serve(ctx context.Context, dialer *bridge.Dialer, target, authorization string) {
	for {
		conn, err := g.listener.Accept()
		if err != nil {
			return
		}
		g.mu.Lock()
		g.open[conn] = struct{}{}
		g.mu.Unlock()
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			defer func() {
				g.mu.Lock()
				delete(g.open, conn)
				g.mu.Unlock()
				_ = conn.Close()
			}()
			if err := g.carry(ctx, conn, dialer, target, authorization); err != nil {
				slog.DebugContext(ctx, "a bound source pull's connection through the pool's proxy ended", "error", err)
			}
		}()
	}
}

// carry answers one connection: a CONNECT to target with the token, carried
// through the pool's proxy. Anything else is refused: 407 without the token,
// which Git answers by sending it, 405 for a request that is not a CONNECT,
// and 421 for a CONNECT to another host, such as a redirect's. Neither is a
// 403, which the bound pull reports as blocked by the pool's proxy.
func (g *GitProxy) carry(ctx context.Context, conn net.Conn, dialer *bridge.Dialer, target, authorization string) error {
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	reader := bufio.NewReader(conn)
	for {
		req, err := http.ReadRequest(reader)
		if err != nil {
			return err
		}
		_ = req.Body.Close()
		if subtle.ConstantTimeCompare([]byte(req.Header.Get("Proxy-Authorization")), []byte(authorization)) != 1 {
			if _, err := io.WriteString(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"discobox\"\r\nContent-Length: 0\r\n\r\n"); err != nil {
				return err
			}
			continue
		}
		if req.Method != http.MethodConnect || !strings.EqualFold(req.Host, target) {
			status := "421 Misdirected Request"
			if req.Method != http.MethodConnect {
				status = "405 Method Not Allowed"
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 "+status+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			return fmt.Errorf("refused %s %s: a bound pull's proxy carries a CONNECT to %s alone", req.Method, req.Host, target)
		}
		break
	}
	_ = conn.SetReadDeadline(time.Time{})
	upstream, err := dialer.Dial(ctx)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return fmt.Errorf("reach the pool's proxy: %w", err)
	}
	defer upstream.Close()
	tunnel, err := connectThrough(ctx, upstream, target)
	if err != nil {
		// A CONNECT the pool's proxy refused is passed on as its 403, so Git
		// reports a refused CONNECT and the pull is answered as blocked by the
		// proxy (gitcache's boundAnswer), not as an unreachable remote.
		status := "502 Bad Gateway"
		if refused := (*connectRefusedError)(nil); errors.As(err, &refused) && refused.code == http.StatusForbidden {
			status = "403 Forbidden"
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 "+status+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return err
	}
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return err
	}
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(tunnel, reader)
		if closer, ok := tunnel.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		}
		done <- err
	}()
	go func() {
		_, err := io.Copy(conn, tunnel)
		if closer, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		}
		done <- err
	}()
	err = <-done
	if second := <-done; err == nil {
		err = second
	}
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
