package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/gitprogress"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

func (s *sandboxService) pullSources(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest) (map[string]sourcecache.Delivery, error) {
	if !req.PullSources.Or(false) {
		return nil, nil
	}
	sources := []workerapimodel.GitSource{}
	if source, ok := req.Config.Source.Get(); ok {
		sources = append(sources, source)
	}
	if refs, ok := req.Config.SourceCodeReferences.Get(); ok {
		for _, source := range refs {
			sources = append(sources, source)
		}
	}
	// Only a create whose bindings carry a Git route can have a bound pull,
	// and only its pulls wait for the create to stage the box's policy: the
	// rest run beside the image pull, as they did before.
	bind := createHasGitRoute(req)
	results := map[string]sourcecache.Delivery{}
	var firstErr error
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, source := range sources {
		key := source.CacheKey.Or("")
		if source.Delivery.Or("") != workerapi.GitSourceDeliveryCache || !strings.HasPrefix(key, "remote/") {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			remote := source.UpstreamUrl.Or("")
			if source.LocalDirectory.Or("") == "" {
				if u, ok := source.URL.Get(); ok {
					remote = u.String()
				}
			}
			checkout, _ := source.Checkout.Get()
			branch := "main"
			if checkout.RefType.Or("") == "branch" {
				branch = checkout.RefName.Or("main")
			}
			if branch == "" {
				branch = "main"
			}
			workspace, _ := source.Workspace.Get()
			result, err := s.pull(ctx, sourcecache.PullRequest{Key: key, Remote: remote, SandboxID: req.SandboxId, Slug: source.Slug.Or(""), Commit: checkout.Commit.Or(""), Branch: branch, Snapshot: workspace.SnapshotRef.Or("") != "", WorkingPath: pullWorkingPath(source)}, bind)
			mu.Lock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			results[source.Slug.Or("")] = result
			mu.Unlock()
		}()
	}
	wg.Wait()
	return results, firstErr
}

func (s *sandboxService) PoolPullSandboxSource(ctx context.Context, body *workerapimodel.PoolSourcePullRequest, params workerapi.PoolPullSandboxSourceParams) (*workerapimodel.SourceDelivery, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	request := sourcecache.PullRequest{Key: body.Key, Remote: body.Remote, SandboxID: params.SandboxId, Slug: params.Slug, Commit: body.Commit, Branch: body.Branch, Snapshot: body.Snapshot.Or(false), WorkingPath: body.WorkingPath.Or("")}
	if c, ok := body.Credential.Get(); ok {
		request.Credential = &sourcecache.Credential{Username: c.Username, Password: c.Password}
	}
	result, err := s.pull(ctx, request, true)
	if err != nil {
		return nil, mapRuntimeError(err)
	}
	out := sourceDeliveryOutput(result)
	return &out, nil
}

// pull runs one pull of a source the way the sandbox's bindings decide
// (Runtime.BindSourcePull, ADR 26-12-21-520 §§2–4): through the pool's proxy
// with its one git route binding, or not at all when it has more than one,
// and otherwise anonymously or with the credential a client lent. A bound
// pull never uses a lent credential: the identity that reads the source is
// the one a person bound to the box. bind false is a create's pull whose
// bindings carry no Git route, which no binding can cover.
func (s *sandboxService) pull(ctx context.Context, request sourcecache.PullRequest, bind bool) (sourcecache.Delivery, error) {
	progress := s.pullProgress(ctx, request.SandboxID, request.Remote)
	u, ok := gitcache.PullURL(request.Key, request.Remote)
	if !ok || !bind {
		return s.runtime.GitCache().Pull(ctx, request, nil, progress)
	}
	binding, err := s.runtime.BindSourcePull(ctx, request.SandboxID, u)
	if err != nil {
		return sourcecache.Delivery{}, err
	}
	defer binding.Close()
	if binding.Conflict() {
		return boundConflict(u, binding.Bindings), nil
	}
	if len(binding.Bindings) > 0 {
		request.Credential = binding.Credential
	}
	result, err := s.runtime.GitCache().Pull(ctx, request, binding.Via, progress)
	result.Bindings = binding.Bindings
	return result, err
}

// createHasGitRoute reports whether any route a create's sentinels are held
// to has a Git block.
func createHasGitRoute(req *workerapimodel.PoolSandboxCreateRequest) bool {
	hasGit := func(lists [][]workerapimodel.SentinelRoute) bool {
		for _, list := range lists {
			for _, route := range list {
				if route.Git.IsSet() {
					return true
				}
			}
		}
		return false
	}
	for _, grants := range req.SentinelGrants.Or(nil) {
		for _, grant := range grants {
			if hasGit(grant.Lists) {
				return true
			}
		}
	}
	for _, lists := range req.SentinelRoutes.Or(nil) {
		if hasGit(lists) {
			return true
		}
	}
	return false
}

// boundConflict is the outcome of a pull or refresh not run because more than
// one git route binding covers the remote (ADR 26-12-21-520 §3).
func boundConflict(u *url.URL, bindings []sourcecache.Binding) sourcecache.Delivery {
	return sourcecache.Delivery{Status: sourcecache.BindingConflict, Protocol: "https", Host: u.Host, Path: strings.TrimPrefix(u.Path, "/"), Bindings: bindings}
}

// sourceDeliveryOutput is a pull's outcome as the pool's API answers it.
func sourceDeliveryOutput(d sourcecache.Delivery) workerapimodel.SourceDelivery {
	return workerapimodel.SourceDelivery{Status: d.Status, Protocol: workerapi.NewOptString(d.Protocol), Host: workerapi.NewOptString(d.Host), Path: workerapi.NewOptString(d.Path), Bindings: sourceBindingsOutput(d.Bindings), Answer: sourceAnswerOutput(d.Answer)}
}

// sourceAnswerOutput is a bound pull's answer, unset when it has none: an
// older server, which never asks for a bound pull, never reads the field.
func sourceAnswerOutput(answer string) workerapi.OptString {
	if answer == "" {
		return workerapi.OptString{}
	}
	return workerapi.NewOptString(answer)
}

// sourceBindingsOutput is a source's bindings as the pool's API names them.
func sourceBindingsOutput(bindings []sourcecache.Binding) []workerapimodel.SourceBinding {
	var out []workerapimodel.SourceBinding
	for _, binding := range bindings {
		out = append(out, workerapimodel.SourceBinding{ID: binding.ID, Env: binding.Env})
	}
	return out
}

// PoolRefreshSandboxSource refreshes a delivered source's namespace from its
// remote (ADR 26-11-24-142 §4). The control plane names the cache and the
// remote, from the sandbox it holds; only the credential is the client's.
func (s *sandboxService) PoolRefreshSandboxSource(ctx context.Context, body *workerapimodel.PoolSourceRefreshRequest, params workerapi.PoolRefreshSandboxSourceParams) (*workerapimodel.SourceRefresh, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	request := sourcecache.RefreshRequest{Key: body.Key, Remote: body.Remote, SandboxID: params.SandboxId, Slug: params.Slug, Branch: body.Branch.Or("")}
	if c, ok := body.Credential.Get(); ok {
		request.Credential = &sourcecache.Credential{Username: c.Username, Password: c.Password}
	}
	result, err := s.refresh(ctx, request)
	switch {
	case errors.Is(err, gitcache.ErrInvalid):
		return nil, newStatusError(http.StatusBadRequest, err.Error())
	case errors.Is(err, gitcache.ErrNotDelivered):
		return nil, newStatusError(http.StatusConflict, err.Error())
	case err != nil:
		return nil, mapRuntimeError(err)
	}
	out := &workerapimodel.SourceRefresh{Status: result.Status, Protocol: workerapi.NewOptString(result.Protocol), Host: workerapi.NewOptString(result.Host), Path: workerapi.NewOptString(result.Path), Bindings: sourceBindingsOutput(result.Bindings), Answer: sourceAnswerOutput(result.Answer)}
	for _, update := range result.Updates {
		out.Updates = append(out.Updates, workerapimodel.SourceRefUpdate{Ref: update.Ref, Old: optString(update.Old), New: optString(update.New)})
	}
	return out, nil
}

// refresh runs one refresh of a delivered source, decided as a pull is
// (ADR 26-12-21-520 §5).
func (s *sandboxService) refresh(ctx context.Context, request sourcecache.RefreshRequest) (sourcecache.Refresh, error) {
	u, ok := gitcache.PullURL(request.Key, request.Remote)
	if !ok {
		return s.runtime.GitCache().Refresh(ctx, request, nil, nil)
	}
	binding, err := s.runtime.BindSourcePull(ctx, request.SandboxID, u)
	if err != nil {
		return sourcecache.Refresh{}, err
	}
	defer binding.Close()
	if binding.Conflict() {
		return sourcecache.Refresh{Delivery: boundConflict(u, binding.Bindings)}, nil
	}
	if len(binding.Bindings) > 0 {
		request.Credential = binding.Credential
	}
	result, err := s.runtime.GitCache().Refresh(ctx, request, binding.Via, nil)
	result.Bindings = binding.Bindings
	return result, err
}

// optString is s, or nothing when it is empty.
func optString(s string) workerapi.OptString {
	if s == "" {
		return workerapi.OptString{}
	}
	return workerapi.NewOptString(s)
}

func pullWorkingPath(source workerapimodel.GitSource) string {
	destination, ok := source.Destination.Get()
	if !ok {
		return ""
	}
	directory, working := destination.Directory.Or(""), destination.WorkingDirectory.Or("")
	if directory == "" || directory == working {
		return ""
	}
	rest, ok := strings.CutPrefix(working, directory)
	if !ok {
		return ""
	}
	return strings.TrimLeft(strings.ReplaceAll(rest, `\`, "/"), "/")
}

func (s *sandboxService) pullProgress(ctx context.Context, sandboxID, remote string) func(gitprogress.Progress) {
	var last time.Time
	source := strings.TrimPrefix(sourcecache.RemoteKey(remote), "remote/")
	s.runtime.PublishSandboxProgress(ctx, sandboxruntime.SandboxProgressObservation{SandboxID: sandboxID, Phase: sandboxruntime.PhaseFetchingSource, Clone: &sandboxruntime.CloneProgress{Source: source}})
	return func(p gitprogress.Progress) {
		if time.Since(last) < 200*time.Millisecond {
			return
		}
		last = time.Now()
		s.runtime.PublishSandboxProgress(ctx, sandboxruntime.SandboxProgressObservation{SandboxID: sandboxID, Phase: sandboxruntime.PhaseFetchingSource, Clone: &sandboxruntime.CloneProgress{Source: source, Stage: string(p.Stage), Objects: p.Objects, ObjectsTotal: p.ObjectsTotal, Bytes: p.Bytes}})
	}
}
