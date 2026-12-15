// Package sandboxgit builds the client's git transport to a sandbox: the URLs of
// the two repositories the control plane proxies, the authentication carried on
// those requests, and the client-side refs that record what has been sent.
//
// It is shared by every direction that transport runs in — create's delivery
// push (ADR 0001) and `discobox push`'s re-push (ADR 0058), so both address a
// sandbox the same way.
package sandboxgit

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// SourcePushBranch is the branch a delivered source's commits land on when
// the source names no branch of its own — a checkout at a bare commit or tag. The
// sandbox checks out the commit itself; this only gives the push somewhere to
// land, and gives the origin repository a HEAD to point at.
const SourcePushBranch = "discobox-source"

// RepositoryURL is the control plane's proxy to a sandbox's own repository — the
// worktree the sandbox works in. The request goes through the server rather than
// to the sandbox: the sandbox sits on a private network the client cannot reach.
func RepositoryURL(serverURL, projectID, sandboxID string, source apimodel.GitSource) (string, error) {
	return repositoryURL(serverURL, projectID, sandboxID, "git-repositories", source)
}

// OriginURL is the proxy to the origin a client delivers a source into and the
// sandbox fetches from: the source's namespace of its pool's cache (ADR
// 26-10-10-545), or the bare repository an earlier pool made for the sandbox
// (ADR 0058 §3). It is a different repository from RepositoryURL's, on its own
// route.
func OriginURL(serverURL, projectID, sandboxID string, source apimodel.GitSource) (string, error) {
	return repositoryURL(serverURL, projectID, sandboxID, "git-origins", source)
}

// PinURL is where a client asks the pool to create the refs of a delivery its
// cache already holds, before it sends anything (ADR 26-10-10-545 §3).
func PinURL(serverURL, projectID, sandboxID string, source apimodel.GitSource) (string, error) {
	origin, err := OriginURL(serverURL, projectID, sandboxID, source)
	if err != nil {
		return "", err
	}
	return origin + sourcecache.PinSuffix, nil
}

// CacheRemoteURL is the proxy to what the pool's cache remembers of a
// cache-delivered source's remote: its branches and tags as project members
// last delivered them, under refs/cache. A client fetches it before it fetches
// the remote itself, so each leg carries only what the next host lacks.
func CacheRemoteURL(serverURL, projectID, sandboxID string, source apimodel.GitSource) (string, error) {
	return repositoryURL(serverURL, projectID, sandboxID, "git-caches", source)
}

func repositoryURL(serverURL, projectID, sandboxID, kind string, source apimodel.GitSource) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	parsed, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parse server URL %q: %w", serverURL, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		// git only speaks URLs, so callers bridge a unix socket or named pipe
		// endpoint to a loopback HTTP address before they get here. Reaching
		// this means a caller passed the raw endpoint instead.
		return "", fmt.Errorf("cannot reach the discobox repository at server endpoint %q: an HTTP endpoint is required", serverURL)
	}
	slug := strings.TrimSpace(source.Slug.Or(""))
	if slug == "" {
		return "", fmt.Errorf("discobox source has no slug to address its repository")
	}
	return fmt.Sprintf("%s/projects/%s/sandboxes/%s/%s/%s.git",
		base, url.PathEscape(projectID), url.PathEscape(sandboxID), kind, url.PathEscape(slug)), nil
}

// AuthConfig is for Git requests to the Discobox control plane. The
// credential lives in the child environment, so Git arguments and traces can
// be logged without printing it. Refuse redirects on authenticated requests
// so this header cannot follow a request away from the server.
func AuthConfig(token, destination string, args []string) ([]string, map[string]string) {
	token = strings.TrimSpace(token)
	if token == "" {
		return args, NoPromptEnv
	}
	env := maps.Clone(NoPromptEnv)
	env["DISCOBOX_GIT_AUTHORIZATION"] = "Authorization: Bearer " + token
	return append([]string{"--config-env=http." + destination + ".extraHeader=DISCOBOX_GIT_AUTHORIZATION", "-c", "http." + destination + ".followRedirects=false"}, args...), env
}

// PushConfig configures an authenticated origin push to tolerate large
// transfers while giving up when the connection stops making progress.
func PushConfig(token, destination string, args []string) ([]string, map[string]string) {
	return AuthConfig(token, destination, append(slices.Clone(StallArgs), args...))
}

// NoPromptEnv makes git fail rather than ask on a terminal: for every push this
// client makes to the control plane's proxy, and for the lookups a create
// makes of a person's own remotes.
//
// The proxy's transport is authenticated by a bearer token (AuthConfig), so
// there is no credential a person could usefully type — but git's own prompt
// and every credential helper open /dev/tty directly rather than stdin, and
// that terminal belongs to whatever the caller is doing: a create narrating
// its steps, an attach that has just handed the terminal back. Output is
// captured either way, so a prompt is a hang with nothing on screen to
// explain it. Git Credential Manager asks in windows of its own, which git's
// prompt setting does not reach, so it is told not to; it still hands over
// what it has stored.
//
// An askpass program is left alone: for a person's own remote it is often how
// the credential arrives (an IDE's terminal hands git its signed-in token
// through one), not a question.
var NoPromptEnv = map[string]string{"GIT_TERMINAL_PROMPT": "0", "GCM_INTERACTIVE": "never"}

// StallArgs make git give up on a transfer that has stopped moving, and only
// on one that has stopped moving.
//
// A caller that cannot interrupt a push still needs it to end (ADR 26-09-05-008 §6 on
// automatic push), and a wall clock is the wrong instrument: the largest
// transfer this client ever makes is a first push carrying everything committed
// since it last pushed, which is exactly the one a deadline would cut in half —
// leaving the origin ahead of a lease that was never written, which is the
// failure the uninterruptible send exists to prevent. git measures the thing
// that actually distinguishes big from wedged, so it is asked to: below 1 KiB/s
// for a minute is a connection that has stopped, at any size.
var StallArgs = []string{"-c", "http.lowSpeedLimit=1024", "-c", "http.lowSpeedTime=60"}

// OriginLeaseRef is where a client records the commit it last pushed to one
// branch of a source's origin repository, in its own repository.
//
// It is what makes a re-push a lease rather than a blind force: the question
// worth asking is not "is the origin where I just read it" but "has anything
// moved it since I last pushed" — which only this client can answer, and only by
// remembering (ADR 0058 §6). It follows the refs/discobox convention used for
// dirty-workspace snapshots and applied commits.
//
// The branch is part of the ref because the lease protects one ref: a client that
// also pushes a second branch for the sandbox to rebase onto has said nothing
// about where the first one should be. Two branch names that cannot coexist in
// refs/heads cannot coexist here either, which is the same constraint git already
// enforces on the branches themselves.
func OriginLeaseRef(sandboxID, slug, branch string) string {
	return "refs/discobox/origin/" + sandboxID + "/" + slug + "/" + branch
}
