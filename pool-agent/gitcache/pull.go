package gitcache

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/discobox-ai/discobox/pkg/gitbackend"
	"github.com/discobox-ai/discobox/pkg/gitprogress"
	"github.com/discobox-ai/discobox/pool-agent/childproc"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// Pull fills a remote cache over HTTPS and pins only objects its remote
// supplied: to this pull's own request, or to an anonymous one it waited on
// (fetchFlight). Temporary refs keep a sandbox caller from inheriting another
// caller's private objects just because they share a cache key.
//
// Every pull is logged as it starts and ends, with its lock waits and the
// time each step took (pullTrace).
//
// via is a bound pull's way through the pool's proxy (ADR 26-12-21-520 §2),
// nil for any other pull. It goes with the request's credential, which is then
// the box's sentinel.
func (s *Store) Pull(ctx context.Context, request sourcecache.PullRequest, via *ProxyRoute, report func(gitprogress.Progress)) (result sourcecache.Delivery, err error) {
	key, remote, sandboxID, slug, commit, branch, snapshot, credential := request.Key, request.Remote, request.SandboxID, request.Slug, request.Commit, request.Branch, request.Snapshot, request.Credential
	trace := startPullTrace(ctx, "pull", key, sandboxID, slug)
	defer func() { trace.finish(ctx, result.Status, err) }()
	u, result, ok := remoteURL(key, remote)
	if !ok {
		return result, nil
	}
	if !validObjectID(commit) || !ValidRef("refs/heads/"+branch) {
		return result, fmt.Errorf("%w: pull checkout", ErrInvalid)
	}
	path, release, err := s.Use(ctx, key)
	if err != nil {
		return result, err
	}
	// A fetch this pull gave up waiting for may run on (fetchFlight): the
	// cache stays held until it ends, so the sweep never prunes under it.
	var left *fetchFlight
	defer func() {
		if left == nil {
			release()
			return
		}
		go func() {
			<-left.done
			release()
		}()
	}()
	trace.step("cacheWait")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	flight, joined, err := s.fetchRemote(ctx, path, u, credential, via, true, trace, report)
	if err != nil {
		left = flight
		return result, err
	}
	trace.shared(joined)
	if joined && flight.fetchErr == nil && !reachable(ctx, path, commit, []string{flight.prefix}) {
		// The fetch this pull joined began before it asked, and the remote
		// may have moved since. It fetches again, shared with every other
		// pull in its place, which brings only what moved; a commit still
		// missing after that is fetched alone below.
		flight.leave()
		if flight, _, err = s.fetchRemote(ctx, path, u, credential, via, true, trace, report); err != nil {
			left = flight
			return result, err
		}
	}
	// The pull's scratch goes before its delivery packs the cache's refs
	// (Delivered), so the pack does not write it into packed-refs only for
	// its delete to rewrite them all again.
	scratch := []func(){func() {
		flight.leave()
		trace.step("cleanup")
	}}
	leave := func() {
		for i := len(scratch) - 1; i >= 0; i-- {
			scratch[i]()
		}
		scratch = nil
	}
	defer leave()
	if flight.fetchErr != nil {
		trace.fetchFailed(flight.fetchErr)
		if via != nil {
			result.Answer = boundAnswer(flight.traced, flight.fetchErr)
		}
		if result.Answer == "" && needsCredential(flight.traced.challenged, flight.fetchErr) {
			result.Status = sourcecache.NeedsCredential
		}
		return result, nil
	}
	prefix := flight.prefix
	if !reachable(ctx, path, commit, []string{prefix}) {
		// Fetch an unadvertised commit into an empty repository first. Fetching
		// its ID directly into a cache that already holds it can be a local no-op,
		// which would falsely vouch that this anonymous remote supplied it. Its
		// scratch is this pull's own: a credential it lends, and the commit it
		// brings, are nobody else's.
		tmp, probePrefix, done, err := s.pullScratch(ctx, path, trace)
		if err != nil {
			return result, err
		}
		scratch = append(scratch, done)
		env, args, err := pullArgs(tmp, u, credential, via)
		if err != nil {
			return result, err
		}
		probe := filepath.Join(tmp, "checkout.git")
		if _, err = git(ctx, "", nil, nil, "init", "--quiet", "--bare", probe); err != nil {
			return result, err
		}
		// The cache's CA setting is pool-owned, and a test/private forge may use it.
		ca, _ := git(ctx, path, nil, nil, "config", "--get", "http.sslCAInfo")
		if ca != "" {
			if _, err = git(ctx, probe, nil, nil, "config", "http.sslCAInfo", ca); err != nil {
				return result, err
			}
		}
		if probed, err := fetch(ctx, probe, env, trace.progress(report), append(args, commit+":refs/heads/checkout")...); err != nil {
			trace.step("fetchCommit")
			trace.fetchFailed(err)
			result.Status = sourcecache.MissingCommit
			if via != nil {
				result.Status, result.Answer = boundProbeStatus(probed, err)
			}
			return result, nil
		}
		if _, err = git(ctx, path, nil, nil, "-c", "gc.auto=0", "-c", "maintenance.auto=false", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", probe, commit+":"+probePrefix+"checkout"); err != nil {
			return result, err
		}
		trace.step("fetchCommit")
	}
	commit, err = git(ctx, path, nil, nil, "rev-parse", "--verify", commit+"^{commit}")
	if err != nil {
		result.Status = sourcecache.MissingCommit
		return result, nil
	}
	if snapshot {
		result.Status = sourcecache.MissingCommit
		return result, nil
	}
	if request.WorkingPath != "" {
		tree, err := git(ctx, path, nil, nil, "ls-tree", commit, "--", request.WorkingPath)
		mode, _, _ := strings.Cut(tree, " ")
		if err != nil || (mode != "040000" && mode != "120000") {
			return result, fmt.Errorf("source %q has no directory %q at its checkout commit", slug, request.WorkingPath)
		}
	}
	refs, err := git(ctx, path, nil, nil, "for-each-ref", "--format=%(refname) %(objectname)", prefix)
	if err != nil {
		return result, err
	}
	namespace := Namespace(sandboxID, slug)
	if !validNamespace(namespace) {
		return result, fmt.Errorf("%w: namespace", ErrInvalid)
	}
	if err = s.markNamespace(path, namespace, sandboxID); err != nil {
		return result, err
	}
	trace.step("readFetched")
	defer s.lockNamespace(path, namespace)()
	trace.step("namespaceWait")
	var updates bytes.Buffer
	// Do not overwrite a branch a concurrent client has already delivered.
	target := namespaceRef(namespace, "refs/heads/"+branch)
	current := resolve(ctx, path, target)
	if current != "" && current != commit {
		result.Status = sourcecache.MissingCommit
		return result, nil
	}
	creates := map[string]string{}
	if current == "" {
		creates[target] = commit
	}
	for _, line := range strings.Split(refs, "\n") {
		ref, object, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		relative := strings.TrimPrefix(ref, prefix)
		switch {
		case strings.HasPrefix(relative, "heads/"):
			fmt.Fprintf(&updates, "update %s %s\n", namespaceRef(namespace, "refs/remotes/origin/"+strings.TrimPrefix(relative, "heads/")), object)
		case strings.HasPrefix(relative, "tags/"):
			fmt.Fprintf(&updates, "update %s %s\n", namespaceRef(namespace, "refs/"+relative), object)
		default:
			continue
		}
	}
	trace.count("namespaceRefs", strings.Count(updates.String(), "\n")+len(creates))
	// One a push created since it was read above is judged the same way: a
	// delivery of this commit already made, or a branch that holds another.
	lost, err := createRefs(ctx, path, updates.Bytes(), creates, func(want, current string) bool { return current == want })
	trace.step("writeNamespace")
	if err != nil {
		return result, fmt.Errorf("deliver branch %s of source %q into namespace %s: %w", branch, slug, namespace, err)
	}
	if len(lost) > 0 {
		result.Status = sourcecache.MissingCommit
		return result, nil
	}
	if err = s.EnsureHead(ctx, path, sandboxID, slug, branch); err != nil {
		return result, err
	}
	result.Status = sourcecache.Delivered
	leave()
	err = s.Delivered(ctx, path, sandboxID, slug, false, "")
	trace.step("delivered")
	return result, err
}

// remoteURL is the HTTPS URL a cache keyed by key pulls from, and the
// credential target a refusal names. ok is false for a key or remote that is
// not one: the result then reads unreachable, which sends the client to
// deliver it itself.
func remoteURL(key, remote string) (*url.URL, sourcecache.Delivery, bool) {
	result := sourcecache.Delivery{Status: sourcecache.Unreachable}
	u, ok := PullURL(key, remote)
	if !ok {
		return nil, result, false
	}
	result.Protocol, result.Host, result.Path = "https", u.Host, strings.TrimPrefix(u.Path, "/")
	return u, result, true
}

// PullURL is the HTTPS URL a pull or refresh of the cache keyed by key
// fetches from, or false for a key or remote that is not one. A bound pull
// is decided against this URL, the one the fetch requests.
func PullURL(key, remote string) (*url.URL, bool) {
	// A creator's own cache of a remote pulls from the same remote.
	key = sourcecache.SharedKey(key)
	normalized, ok := strings.CutPrefix(key, "remote/")
	if !ok {
		return nil, false
	}
	u, err := url.Parse(remote)
	if err != nil || u.Scheme != "https" {
		u, err = url.Parse("https://" + normalized)
	}
	if err != nil || u.Host == "" || u.User != nil || sourcecache.RemoteKey(u.String()) != key {
		return nil, false
	}
	if strings.IndexFunc(u.Host+u.Path, unicode.IsControl) >= 0 {
		return nil, false
	}
	return u, true
}

// pullScratch makes a pull's private directory inside the cache and the
// prefix of its temporary refs, and done removes both. A pull fetches into
// those refs first, so that it writes only what its remote supplied, to it or
// to the shared fetch it waited on (fetchFlight).
//
// done is a step of trace's of its own, cleanup.
func (s *Store) pullScratch(ctx context.Context, path string, trace *pullTrace) (tmp, prefix string, done func(), err error) {
	tmp, err = os.MkdirTemp(path, "pull-")
	if err != nil {
		return "", "", nil, err
	}
	prefix = pullRefPrefix + filepath.Base(tmp) + "/"
	return tmp, prefix, func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		refs, _ := git(cleanup, path, nil, nil, "for-each-ref", "--format=%(refname)", prefix)
		var deletes bytes.Buffer
		for _, r := range strings.Fields(refs) {
			fmt.Fprintf(&deletes, "delete %s\n", r)
		}
		if deletes.Len() > 0 {
			// One transaction: a delete takes packed-refs.lock, which every
			// user of the cache shares.
			// One that fails is left to the next pack
			// (removeFinishedScratch), which finds this pull's directory
			// gone.
			if err := s.writeShared(path, trace, func() error {
				_, err := git(cleanup, path, deletes.Bytes(), nil, "update-ref", "--stdin")
				return err
			}); err != nil {
				slog.Warn("remove a git cache pull's scratch refs; the next pack of the cache removes them", "cache", path, "prefix", prefix, "error", err)
			}
		}
		_ = os.RemoveAll(tmp)
		trace.step("cleanup")
	}, nil
}

// ProxyRoute is how Git reaches a remote through the pool's proxy for a bound
// pull: the HTTP proxy that carries its connections to the pool proxy under
// the box's client certificate, with its token in the URL, and the CA file it
// trusts for the remote's host, the pool proxy's own MITM CA vouching for
// that host alone.
type ProxyRoute struct {
	URL    string
	CAFile string
}

// pullRefPrefix is where a pull or refresh fetches to, each under a prefix of
// its own (pullScratch), before anything is written where a box reads it.
const pullRefPrefix = "refs/discobox-pulls/"

// pullArgs are the environment and leading arguments of a fetch from u: no
// prompt, no helper, HTTPS only, and a low-speed bound on silence that lets a
// large history move. A lent credential, or a bound pull's sentinel, reaches
// Git through an askpass program in tmp, from this process's environment
// only.
func pullArgs(tmp string, u *url.URL, credential *sourcecache.Credential, via *ProxyRoute) (env, args []string, err error) {
	env = []string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=" + os.DevNull}
	if credential != nil {
		helper := filepath.Join(tmp, "askpass")
		//nolint:gosec // Non-secret askpass program must execute, inside a private directory.
		if err := os.WriteFile(helper, []byte("#!/bin/sh\ncase \"$1\" in *sername*) printf '%s\\n' \"$DISCOBOX_PULL_USERNAME\";; *) printf '%s\\n' \"$DISCOBOX_PULL_PASSWORD\";; esac\n"), 0700); err != nil {
			return nil, nil, err
		}
		env = []string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=" + helper, "DISCOBOX_PULL_USERNAME=" + credential.Username, "DISCOBOX_PULL_PASSWORD=" + credential.Password}
	}
	// The connectivity walk after the fetch stops at the cache's own record
	// of its remote: every namespace's copy of it, and every other pull's
	// scratch, are hidden from it (a git that predates fetch.hideRefs walks
	// them all, as before). Git's own maintenance stays off: it would pack
	// the cache's refs outside writeShared, and Delivered packs them inside.
	args = []string{"-c", "credential.helper=", "-c", "http.followRedirects=false", "-c", "http.lowSpeedLimit=1", "-c", "http.lowSpeedTime=60", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "gc.auto=0", "-c", "maintenance.auto=false",
		"-c", "fetch.hideRefs=refs/namespaces/", "-c", "fetch.hideRefs=" + pullRefPrefix,
		"fetch", "--progress", "--no-tags", "--no-write-fetch-head", u.String()}
	if credential != nil {
		args = append([]string{"-c", "http.proactiveAuth=basic"}, args...)
	}
	if credential != nil && via != nil {
		// A bound pull (ADR 26-12-21-520 §2): through the pool's proxy, as
		// the box, trusting the proxy's CA for the remote's host alone. Set
		// as command-line configuration, it wins over the cache's own CA
		// setting. The proxy's URL holds its token, so it goes in the
		// environment, which only this user reads, and not in the arguments.
		env = append(env, "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=http.proxy", "GIT_CONFIG_VALUE_0="+via.URL, "GIT_CONFIG_KEY_1=http.sslCAInfo", "GIT_CONFIG_VALUE_1="+via.CAFile)
	}
	return env, args, nil
}

// needsCredential reports whether a failed fetch was refused for want of a
// credential. Git asks askpass for an HTTP credential only after an auth
// challenge. A 401 counts only in Git's own words: the message names the
// remote's URL, whose port or path can hold the digits.
func needsCredential(challenged bool, err error) bool {
	message := err.Error()
	return challenged || strings.Contains(message, "could not read Username") || strings.Contains(message, "Authentication failed") || strings.Contains(message, "returned error: 401")
}

// recordFetched points the cache's shared record of its remote at what the
// fetch into prefix brought, as every pull does (ADR 26-10-23-948 §1).
func (s *Store) recordFetched(ctx context.Context, path, prefix string, trace *pullTrace) error {
	fetched, err := git(ctx, path, nil, nil, "for-each-ref", "--format=%(refname) %(objectname)", prefix)
	if err != nil {
		return err
	}
	var remoteUpdates bytes.Buffer
	for _, line := range strings.Split(fetched, "\n") {
		ref, object, ok := strings.Cut(line, " ")
		if ok {
			fmt.Fprintf(&remoteUpdates, "update %s %s\n", RemoteRefPrefix+strings.TrimPrefix(ref, prefix), object)
		}
	}
	trace.count("fetchedRefs", strings.Count(remoteUpdates.String(), "\n"))
	if remoteUpdates.Len() == 0 {
		return nil
	}
	return s.writeShared(path, trace, func() error {
		_, err := git(ctx, path, remoteUpdates.Bytes(), nil, "update-ref", "--stdin")
		return err
	})
}

// fetch reports Git's numeric meters without retaining remote-controlled prose.
func fetch(ctx context.Context, path string, env []string, report func(gitprogress.Progress), args ...string) (fetchTrace, error) {
	//nolint:gosec // Fixed executable; HTTPS URL and refspecs are validated by Pull.
	cmd := exec.CommandContext(ctx, "git", args...)
	stopGently(cmd)
	asFetchGroup(cmd)
	cmd.Env = append(gitbackend.BaseEnv(), env...)
	cmd.Env = append(cmd.Env, "GIT_DIR="+path, "LC_ALL=C")
	stderr := &gitprogress.Writer{Report: report}
	cmd.Stderr = stderr
	// Curl's response headers are needed to distinguish a challenged 403 from
	// an ordinary denial. Send traces to a pipe, never a file or stderr: only
	// the challenge bit survives, and request headers/data are never retained.
	reader, writer, err := os.Pipe()
	if err != nil {
		return fetchTrace{}, err
	}
	defer reader.Close()
	cmd.ExtraFiles = []*os.File{writer}
	cmd.Env = append(cmd.Env, "GIT_TRACE_CURL=3", "GIT_TRACE_CURL_NO_DATA=1", "GIT_TRACE_REDACT=1")
	traced := make(chan fetchTrace, 1)
	go func() { traced <- readFetchTrace(reader) }()
	err = childproc.Run(cmd)
	_ = writer.Close()
	answer := <-traced
	if err != nil {
		return answer, fmt.Errorf("fetch: %w: %s", err, stderr.String())
	}
	return fetchTrace{}, nil
}

// refusedConnect reports whether Git's message says a proxy answered its
// CONNECT with a 403, in either curl's older words or its newer ones.
func refusedConnect(message string) bool {
	return strings.Contains(message, "Received HTTP code 403 from proxy after CONNECT") || strings.Contains(message, "CONNECT tunnel failed, response 403")
}

// fetchTrace is what a failed fetch's header trace says: whether a 403 came
// with an authentication challenge, and the status of the last response.
type fetchTrace struct {
	challenged bool
	status     int
}

// readFetchTrace consumes the bounded header trace without logging any of it.
func readFetchTrace(reader io.Reader) fetchTrace {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 16<<10)
	var out fetchTrace
	forbidden := false
	for scanner.Scan() {
		_, header, ok := strings.Cut(scanner.Text(), "<= Recv header: ")
		if !ok {
			continue
		}
		lower := strings.ToLower(header)
		if strings.HasPrefix(lower, "http/") {
			parts := strings.Fields(lower)
			out.status = 0
			if len(parts) > 1 {
				out.status, _ = strconv.Atoi(parts[1])
			}
			forbidden = out.status == 403
		}
		if forbidden && strings.HasPrefix(lower, "www-authenticate:") && strings.TrimSpace(strings.TrimPrefix(lower, "www-authenticate:")) != "" {
			out.challenged = true
		}
	}
	if scanner.Err() != nil {
		out = fetchTrace{}
	}
	// A malicious overlong line must neither grow memory nor block Git's pipe.
	_, _ = io.Copy(io.Discard, reader)
	return out
}

// boundProbeStatus is the status and answer of a bound pull whose fetch of an
// unadvertised commit failed. The fetch can fail for the reasons the pull's
// first fetch can, so it is MissingCommit only when Git says the remote has
// no such object, and otherwise says what failed rather than blame the
// commit: NeedsCredential for a refused credential, and Unreachable, with
// boundAnswer's answer, for anything else.
func boundProbeStatus(trace fetchTrace, err error) (status, answer string) {
	if answer = boundAnswer(trace, err); answer != "" {
		return sourcecache.Unreachable, answer
	}
	if needsCredential(trace.challenged, err) {
		return sourcecache.NeedsCredential, ""
	}
	if missingObject(err.Error()) {
		return sourcecache.MissingCommit, ""
	}
	return sourcecache.Unreachable, ""
}

// missingObject reports whether Git's message says the remote refused a want
// because it has no such object, or will not serve one it does not advertise.
func missingObject(message string) bool {
	for _, words := range []string{"not our ref", "unadvertised object", "couldn't find remote ref"} {
		if strings.Contains(message, words) {
			return true
		}
	}
	return false
}

// boundAnswer is what a bound pull's failed fetch says beyond its status
// (ADR 26-12-21-520 §4): a refusal by the pool's proxy, or the remote's 404
// or unchallenged 403. A refusal by the proxy is checked first, since the
// proxy refuses a CONNECT with a 403 of its own. The proxy's refusals reach
// Git's message as "blocked by proxy:" (an advertisement's text/plain body,
// or an RPC's ERR packet), and a refused CONNECT as Git's own words. A remote
// could print the same words, but only to word its own refusal of this fetch.
// It is empty for a refusal of the credential, which NeedsCredential names.
//
// A bound pull's CONNECT goes to the pool agent's loopback proxy, which
// passes a CONNECT the pool's proxy refused on as a 403 and answers with a
// 403 nothing else: its own refusal of another host, such as a redirect's,
// is a 421, and a failure to reach the pool's proxy a 502.
func boundAnswer(trace fetchTrace, err error) string {
	message := err.Error()
	switch {
	case strings.Contains(message, "blocked by proxy:") || refusedConnect(message):
		return sourcecache.AnswerBlocked
	case needsCredential(trace.challenged, err):
		return ""
	case trace.status == 404:
		return sourcecache.AnswerNotFound
	case trace.status == 403:
		return sourcecache.AnswerForbidden
	}
	return ""
}
