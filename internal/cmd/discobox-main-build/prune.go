package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/version"
)

// client is just enough of the GitHub REST API for pruning.
type client struct {
	api   string
	token string
	http  *http.Client
}

func newClient(api, token string) *client {
	return &client{api: strings.TrimRight(api, "/"), token: token, http: &http.Client{Timeout: time.Minute}}
}

func (c *client) do(ctx context.Context, method, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.api+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(body)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// pages fetches every page of a list, a hundred at a time.
func pages[T any](ctx context.Context, c *client, path string) ([]T, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var all []T
	for page := 1; ; page++ {
		var batch []T
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s%sper_page=100&page=%d", path, sep, page), &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			return all, nil
		}
	}
}

type githubRelease struct {
	ID      int64  `json:"id"`
	TagName string `json:"tag_name"`
	// CreatedAt is the date of the commit the tag points to, not of the
	// release: every main build is tagged on discobox-main's one placeholder
	// commit, so it is the same old date for all of them.
	CreatedAt time.Time `json:"created_at"`
	// PublishedAt is when the build was published; null on a draft.
	PublishedAt *time.Time `json:"published_at"`
	// Draft is a build whose upload never finished: release:publish makes
	// one a draft until its assets are up. GitHub creates no tag for it.
	Draft bool `json:"draft"`
}

// published is when the build was published, which is its age; a draft,
// never published, falls back to created_at.
func (r githubRelease) published() time.Time {
	if r.PublishedAt != nil {
		return *r.PublishedAt
	}
	return r.CreatedAt
}

type packageVersion struct {
	ID        int64     `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	Metadata  struct {
		Container struct {
			Tags []string `json:"tags"`
		} `json:"container"`
	} `json:"metadata"`
}

type pruner struct {
	releases, packages *client
	repo, owner        string
	// images are the owner's discobox-* container packages to prune, by
	// name. GitHub lists an organization's packages only to a classic token,
	// never to the workflow's GITHUB_TOKEN, which can still read and delete a
	// named package's versions when its repository pushed them.
	images []string
	cutoff time.Time
	dryRun bool
	log    io.Writer
}

// prune deletes the main builds published before the cutoff, the newest published
// one excepted, and then the image versions that belonged only to main builds
// that are gone. A draft is a publish that failed partway and is never what
// the channel serves, so it is never the one kept, and it has no tag to delete.
// Releases first, so a build whose images could not be deleted is no longer
// installable, and the next run retries its images on their own. Only a
// discobox-* package is ever pruned, and an image that is not one fails the
// run before anything is deleted.
func (p pruner) prune(ctx context.Context) error {
	for _, name := range p.images {
		if !strings.HasPrefix(name, "discobox-") {
			return fmt.Errorf("image %q is not a discobox-* package", name)
		}
	}
	releases, err := pages[githubRelease](ctx, p.releases, "/repos/"+p.repo+"/releases")
	if err != nil {
		return err
	}
	var builds []githubRelease
	for _, r := range releases {
		if version.MainBuild(r.TagName) {
			builds = append(builds, r)
		}
	}
	// Newest published first. The ID breaks a tie, so the build kept as the
	// newest is never left to an unstable sort.
	sort.Slice(builds, func(i, j int) bool {
		a, b := builds[i].published(), builds[j].published()
		if !a.Equal(b) {
			return a.After(b)
		}
		return builds[i].ID > builds[j].ID
	})
	kept := map[string]bool{}
	newest := true
	for _, r := range builds {
		if !r.Draft && newest {
			newest = false
			kept[r.TagName] = true
			continue
		}
		if !r.published().Before(p.cutoff) {
			kept[r.TagName] = true
			continue
		}
		fmt.Fprintf(p.log, "deleting main build %s (%s)\n", r.TagName, r.published().Format(time.DateOnly))
		if p.dryRun {
			continue
		}
		if err := p.releases.do(ctx, http.MethodDelete, fmt.Sprintf("/repos/%s/releases/%d", p.repo, r.ID), nil); err != nil {
			return err
		}
		if r.Draft {
			continue
		}
		if err := p.releases.do(ctx, http.MethodDelete, "/repos/"+p.repo+"/git/refs/tags/"+url.PathEscape(r.TagName), nil); err != nil {
			return err
		}
	}
	fmt.Fprintf(p.log, "kept %d main build(s)\n", len(kept))
	return p.pruneImages(ctx, kept)
}

// pruneImages deletes each version of p.images older than the cutoff whose
// every tag is a main build's that is no longer kept. A version that also
// carries a release's tag, or :latest, is never one.
//
// The images are the ones the build being published pushed (releaseImages),
// so an image a later build no longer pushes is no longer pruned: its old
// main-build tags stay until it is deleted by hand.
//
// An untagged version, an index's per-platform or attestation manifest, is
// never deleted, even once the index that named it is gone. The bundles are
// reproducible (fixed file times, unversioned binaries), so one platform's
// manifest is routinely the same bytes, and so the same ghcr version, in many
// builds and releases: deleting it with one index breaks every other that
// names it, and knowing none does means reading every remaining index on
// every run. What is left behind is manifests, not layers.
func (p pruner) pruneImages(ctx context.Context, kept map[string]bool) error {
	base, err := p.packagesBase(ctx)
	if err != nil {
		return err
	}
	for _, name := range p.images {
		path := base + "/container/" + url.PathEscape(name) + "/versions"
		versions, err := pages[packageVersion](ctx, p.packages, path)
		if err != nil {
			return err
		}
		for _, v := range versions {
			tags := v.Metadata.Container.Tags
			if len(tags) == 0 || !v.CreatedAt.Before(p.cutoff) {
				continue
			}
			prunable := true
			for _, tag := range tags {
				if !version.MainBuild(tag) || kept[tag] {
					prunable = false
					break
				}
			}
			if !prunable {
				continue
			}
			fmt.Fprintf(p.log, "deleting %s:%s\n", name, strings.Join(tags, ","))
			if p.dryRun {
				continue
			}
			if err := p.packages.do(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", path, v.ID), nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// packagesBase is where the owner's packages are listed: an organization's
// and a user's live under different paths.
func (p pruner) packagesBase(ctx context.Context) (string, error) {
	var owner struct {
		Type string `json:"type"`
	}
	if err := p.packages.do(ctx, http.MethodGet, "/users/"+url.PathEscape(p.owner), &owner); err != nil {
		return "", err
	}
	if owner.Type == "Organization" {
		return "/orgs/" + url.PathEscape(p.owner) + "/packages", nil
	}
	return "/users/" + url.PathEscape(p.owner) + "/packages", nil
}
