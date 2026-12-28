package proxyagent

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

func gitTestRoutes(t *testing.T, texts ...string) []secretroute.Route {
	t.Helper()
	var out []secretroute.Route
	for _, text := range texts {
		route, err := secretroute.Parse(text)
		if err != nil {
			t.Fatalf("parse %q: %v", text, err)
		}
		out = append(out, route)
	}
	return out
}

func TestGitRouteBindingsQualifyOnlyThroughAGitFetchRoute(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Minute)
	grant := func(binding string, lists ...[]secretroute.Route) []secretroute.Grant {
		return []secretroute.Grant{{Lists: lists, Binding: binding}}
	}
	doc := secretsDoc{
		Clients: map[string][]string{"sb": {"S-GIT", "S-HOST", "S-PUSH", "S-LAPSED", "S-NARROWED", "S-OTHER"}},
		Routes: map[string]map[string][]secretroute.Grant{"sb": {
			// A git=fetch route for the repository qualifies.
			"S-GIT": grant("b-git", gitTestRoutes(t, "github.com/acme/web git=fetch")),
			// A plain host route allows the requests, but is no opt-in.
			"S-HOST": grant("b-host", gitTestRoutes(t, "github.com")),
			// A route for pushes alone does not allow a fetch.
			"S-PUSH": grant("b-push", gitTestRoutes(t, "github.com/acme/web git=push")),
			// A lapsed grant allows nothing.
			"S-LAPSED": {{Lists: [][]secretroute.Route{gitTestRoutes(t, "github.com/acme/web git=fetch")}, ExpiresAt: &past, Binding: "b-lapsed"}},
			// A secret's host route narrowed by its binding's git route
			// qualifies: both lists allow the fetch, and one through Git.
			"S-NARROWED": grant("b-narrowed", gitTestRoutes(t, "github.com"), gitTestRoutes(t, "github.com/acme/** git=fetch")),
			// A git route for another repository does not cover this one.
			"S-OTHER": grant("b-other", gitTestRoutes(t, "github.com/acme/other git=fetch")),
		}},
		Environment: map[string]map[string]string{"sb": {"GH_TOKEN": "S-GIT", "GITHUB_TOKEN": "S-GIT", "ACME": "S-NARROWED"}},
	}
	for _, remote := range []string{"https://github.com/acme/web", "https://github.com/acme/web.git"} {
		u, err := url.Parse(remote)
		if err != nil {
			t.Fatal(err)
		}
		got := gitRouteBindings(doc, "sb", u, now)
		want := []GitRouteBinding{
			{Sentinel: "S-GIT", Binding: sourcecache.Binding{ID: "b-git", Env: []string{"GH_TOKEN", "GITHUB_TOKEN"}}},
			{Sentinel: "S-NARROWED", Binding: sourcecache.Binding{ID: "b-narrowed", Env: []string{"ACME"}}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: bindings = %#v, want %#v", remote, got, want)
		}
	}
	if got := gitRouteBindings(doc, "another-sandbox", mustURL(t, "https://github.com/acme/web"), now); len(got) != 0 {
		t.Fatalf("another sandbox's bindings = %#v, want none", got)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestAwaitSecretsAppliedWaitsForTheProxysMark(t *testing.T) {
	root := withTestRoot(t)
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-A"}}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	doc, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Serial == 0 {
		t.Fatal("a write left the document's serial at 0")
	}

	// A proxy that has never marked what it holds is an older one, which
	// never will: the pull does not wait for it.
	if err := AwaitSecretsApplied(t.Context(), root, testProjectID, testPoolID); err != nil {
		t.Fatalf("await with no mark: %v", err)
	}

	// A current proxy marks what it loaded first, a pool's missing file
	// with serial 0 included, and has not taken a later write up.
	markSecretsApplied(path, secretsDoc{})
	if data, err := os.ReadFile(appliedSecretsFile(path)); err != nil || string(data) != "0" {
		t.Fatalf("a serial-0 document's mark = %q, %v; want 0", data, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := AwaitSecretsApplied(ctx, root, testProjectID, testPoolID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("await before the proxy took the document up = %v, want the context's deadline", err)
	}

	markSecretsApplied(path, doc)
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := AwaitSecretsApplied(ctx, root, testProjectID, testPoolID); err != nil {
		t.Fatalf("await after the proxy took the document up: %v", err)
	}

	// A later write is not applied by the earlier mark.
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-B"}}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := AwaitSecretsApplied(ctx, root, testProjectID, testPoolID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("await of a newer write = %v, want the context's deadline", err)
	}
}

func TestGitProxyCarriesOnlyAnAuthorizedConnectToTheRemote(t *testing.T) {
	const target = "github.com:443"
	authorization := "Basic " + base64.StdEncoding.EncodeToString([]byte("pull:token"))
	exchange := func(t *testing.T, requests ...string) []int {
		t.Helper()
		client, server := net.Pipe()
		defer client.Close()
		g := &GitProxy{}
		done := make(chan error, 1)
		go func() { done <- g.carry(context.Background(), server, nil, target, authorization) }()
		reader := bufio.NewReader(client)
		var codes []int
		for _, request := range requests {
			go func() { _, _ = client.Write([]byte(request)) }()
			resp, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatalf("read the answer to %q: %v", request, err)
			}
			_ = resp.Body.Close()
			codes = append(codes, resp.StatusCode)
		}
		_ = client.Close()
		<-done
		return codes
	}
	connect := func(host, auth string) string {
		req := "CONNECT " + host + " HTTP/1.1\r\nHost: " + host + "\r\n"
		if auth != "" {
			req += "Proxy-Authorization: " + auth + "\r\n"
		}
		return req + "\r\n"
	}

	if got := exchange(t, connect(target, "")); !reflect.DeepEqual(got, []int{http.StatusProxyAuthRequired}) {
		t.Fatalf("CONNECT without the token = %v, want 407", got)
	}
	wrong := "Basic " + base64.StdEncoding.EncodeToString([]byte("pull:other"))
	if got := exchange(t, connect(target, wrong)); !reflect.DeepEqual(got, []int{http.StatusProxyAuthRequired}) {
		t.Fatalf("CONNECT with another token = %v, want 407", got)
	}
	if got := exchange(t, connect("gitlab.com:443", authorization)); !reflect.DeepEqual(got, []int{http.StatusMisdirectedRequest}) {
		t.Fatalf("CONNECT to another host = %v, want 421", got)
	}
	get := "GET http://github.com/acme/web HTTP/1.1\r\nHost: github.com\r\nProxy-Authorization: " + authorization + "\r\n\r\n"
	if got := exchange(t, get); !reflect.DeepEqual(got, []int{http.StatusMethodNotAllowed}) {
		t.Fatalf("a plain GET = %v, want 405", got)
	}
	// Git asks without the token first, and again with it once told to.
	if got := exchange(t, connect("gitlab.com:443", ""), connect("gitlab.com:443", authorization)); !reflect.DeepEqual(got, []int{http.StatusProxyAuthRequired, http.StatusMisdirectedRequest}) {
		t.Fatalf("a 407 then a CONNECT to another host = %v, want 407 then 421", got)
	}
}

// A new pool's proxy marks its first load before the pool agent has made the
// directory SecretsFile goes in.
func TestTheProxyMarksAFirstLoadInAMissingDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not", "yet", "secrets.json")
	markSecretsApplied(path, secretsDoc{})
	if data, err := os.ReadFile(appliedSecretsFile(path)); err != nil || string(data) != "0" {
		t.Fatalf("mark = %q, %v; want 0", data, err)
	}
}
