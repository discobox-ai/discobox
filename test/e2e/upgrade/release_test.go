package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/mod/semver"

	"github.com/discobox-ai/discobox/pkg/releasemanifest"
	"github.com/discobox-ai/discobox/pkg/serverstage"
	"github.com/discobox-ai/discobox/pkg/version"
)

const (
	owner = "discobox-ai"
	// The words toEnv takes instead of a version, which are the names of the
	// release channels.
	newestMainBuild = "main"
	newestRelease   = "edge"
)

// release is a published release, or a main build.
type release struct {
	version  string
	manifest releasemanifest.Manifest
	// manifestFile is the manifest on disk, which the server reads.
	manifestFile string
	// cli and server are the release's binaries.
	cli, server string
}

// published is a release as GitHub's API lists it. A release is stable once a
// person has cleared its prerelease mark.
type published struct {
	Tag        string `json:"tag_name"`
	Prerelease bool   `json:"prerelease"`
	Draft      bool   `json:"draft"`
}

// lastWithoutBoot is the last release whose boxes do not say when they started
// (runStartedAt), so that a restart to it cannot be seen.
const lastWithoutBoot = "v0.20.0"

// findReleases turns what the caller asked for into two versions.
func findReleases() error {
	var err error
	if suite.to.version == newestMainBuild {
		if suite.to.version, err = findMainBuild(); err != nil {
			return err
		}
	}
	if suite.to.version == newestRelease || suite.from.version == "" {
		var list []published
		data, err := get("https://api.github.com/repos/" + owner + "/discobox/releases?per_page=100")
		if err == nil {
			err = json.Unmarshal(data, &list)
		}
		if err != nil {
			return fmt.Errorf("list the releases: %w", err)
		}
		if suite.to.version == newestRelease {
			suite.to.version = pick(list, func(published) bool { return true })
		}
		if suite.from.version == "" {
			// Not the newest stable release alone: a run for a release that is
			// stable by now would upgrade it to itself.
			suite.from.version = pick(list, func(r published) bool {
				return !r.Prerelease && semver.Compare(r.Tag, suite.to.version) < 0
			})
		}
	}
	if err := checkVersions(suite.from.version, suite.to.version); err != nil {
		return err
	}
	fmt.Printf("upgrading %s to %s\n", suite.from.version, suite.to.version)
	return nil
}

func checkVersions(from, to string) error {
	if !semver.IsValid(from) || !semver.IsValid(to) || semver.Compare(from, to) >= 0 {
		return fmt.Errorf("the versions are %q and %q, want two releases, the older one first", from, to)
	}
	if semver.Compare(to, lastWithoutBoot) <= 0 {
		return fmt.Errorf("the version to upgrade to = %s, want one after %s: only those say when a box started, which the box upgrade waits for", to, lastWithoutBoot)
	}
	return nil
}

// pick is the newest listed version that suits, or "".
func pick(list []published, suits func(published) bool) string {
	var newest string
	for _, r := range list {
		// The repository releases the VM image under tags of another form.
		if !r.Draft && semver.IsValid(r.Tag) && suits(r) && semver.Compare(r.Tag, newest) > 0 {
			newest = r.Tag
		}
	}
	return newest
}

// findMainBuild asks GitHub where the latest main build's page is, whose
// address ends in its version. Every main build is marked latest when it is
// published.
func findMainBuild() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://github.com/"+owner+"/discobox-main/releases/latest", nil)
	if err != nil {
		return "", err
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close() //nolint:errcheck // A HEAD has no body.
	page, err := resp.Location()
	if err != nil {
		return "", fmt.Errorf("find the newest main build: %s: %w", resp.Status, err)
	}
	build := path.Base(page.Path)
	if !version.MainBuild(build) {
		return "", fmt.Errorf("the newest main build's page is %s, want one that ends in its version", page)
	}
	return build, nil
}

// get downloads a small file. GITHUB_TOKEN is optional: without it, GitHub
// limits how often an address may ask its API.
func get(url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if token := os.Getenv("GITHUB_TOKEN"); token != "" && req.URL.Host == "api.github.com" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck // Read to its end below.
	data, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s answered %s: %.300s", url, resp.Status, data)
	}
	return data, err
}

// downloadReleases downloads both releases at the same time.
func downloadReleases() error {
	done := make(chan error, 2)
	for _, r := range []*release{&suite.from, &suite.to} {
		go func() { done <- r.download() }()
	}
	return errors.Join(<-done, <-done)
}

// download gets the release's CLI, server, and base image. The CLI and server
// must have the digests that the release's manifest gives.
func (r *release) download() error {
	const platform = "linux-amd64"
	repo := "discobox"
	if version.MainBuild(r.version) {
		repo = "discobox-main"
	}
	data, err := get(fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/discobox-manifest-%s.json", owner, repo, r.version, platform))
	if err != nil {
		return err
	}
	if r.manifest, err = releasemanifest.Parse(data); err != nil {
		return err
	}
	if r.manifest.Version != r.version {
		return fmt.Errorf("the manifest of %s is for %q", r.version, r.manifest.Version)
	}
	r.manifestFile = filepath.Join(suite.dir, "manifest-"+r.version+".json")
	if err := os.WriteFile(r.manifestFile, data, 0o600); err != nil {
		return err
	}
	if r.cli, err = stage(r.manifest.Clients, "discobox"); err != nil {
		return err
	}
	if r.server, err = stage(r.manifest.Servers, "discobox-server"); err != nil {
		return err
	}
	// Before the upgrade, so that a slow registry does not use up the five
	// minutes that the new server waits for its pools.
	_, err = docker(10*time.Minute, "pull", "--quiet", r.manifest.Images.SandboxBase)
	return err
}

// stage downloads the command for this platform, as the CLI downloads its
// server: from the first of its addresses that serves the right digest.
func stage(all []serverstage.Manifest, command string) (string, error) {
	for _, m := range all {
		if m.Command != command || m.OS != "linux" || m.Arch != "amd64" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		dir, err := serverstage.Stage(ctx, m, serverstage.Options{Root: filepath.Join(suite.dir, "bin", command)})
		return filepath.Join(dir, command), err
	}
	return "", fmt.Errorf("the release's manifest has no %s for linux/amd64", command)
}

func TestTheOldReleaseIsTheNewestStableOneBeforeTheNewRelease(t *testing.T) {
	list := []published{
		{Tag: "vm/v9.0.0"},
		{Tag: "v0.22.0", Draft: true},
		{Tag: "v0.21.0"},
		{Tag: "v0.21.0-rc.2", Prerelease: true},
		{Tag: "v0.20.1", Prerelease: true},
		{Tag: "v0.9.0"},
		{Tag: "v0.20.0"},
	}
	for _, tc := range []struct{ to, want string }{
		{"v0.21.0", "v0.20.0"},
		{"v0.21.0-rc.2", "v0.20.0"},
		{"v0.20.1-main.5030.gced2d39", "v0.20.0"},
		{"v0.21.1-main.1.g0000000", "v0.21.0"},
		{"v0.9.0", ""},
	} {
		got := pick(list, func(r published) bool { return !r.Prerelease && semver.Compare(r.Tag, tc.to) < 0 })
		if got != tc.want {
			t.Errorf("the release to upgrade to %s from = %q, want %q", tc.to, got, tc.want)
		}
	}
	if got, want := pick(list, func(published) bool { return true }), "v0.21.0"; got != want {
		t.Errorf("the newest release = %q, want %q", got, want)
	}
}

func TestAnUpgradeThatTheTestCannotCheckIsRefused(t *testing.T) {
	for _, c := range []struct {
		from, to string
		ok       bool
	}{
		{"v0.20.0", "v0.21.0-rc.1", true},
		{"v0.20.0", "v0.20.1-main.5030.gced2d39", true},
		{"v0.19.5", "v0.20.0", false},
		{"v0.21.0", "v0.21.0", false},
		{"v0.21.0", "v0.21.0-rc.2", false},
		{"", "v0.21.0", false},
	} {
		if err := checkVersions(c.from, c.to); (err == nil) != c.ok {
			t.Errorf("checkVersions(%q, %q) = %v, want ok = %t", c.from, c.to, err, c.ok)
		}
	}
}
