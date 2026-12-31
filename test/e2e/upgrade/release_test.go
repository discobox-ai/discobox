package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"testing"
	"time"

	"golang.org/x/mod/semver"

	"github.com/discobox-ai/discobox/pkg/releasemanifest"
	"github.com/discobox-ai/discobox/pkg/serverstage"
	"github.com/discobox-ai/discobox/pkg/version"
	"github.com/discobox-ai/discobox/test/e2e/testcli"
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
	// manifestURL and manifestText are where the manifest came from and all of
	// it.
	manifestURL, manifestText string
	// cli is a copy of the release's CLI, once it was installed.
	cli testcli.Client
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

// downloadManifests gets what each release says of its binaries, images, and
// bundles. The checks compare the running server and boxes with it.
func downloadManifests() error {
	return errors.Join(suite.from.downloadManifest(), suite.to.downloadManifest())
}

func (r *release) downloadManifest() error {
	repo := "discobox"
	if version.MainBuild(r.version) {
		repo = "discobox-main"
	}
	r.manifestURL = fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/discobox-manifest-linux-amd64.json", owner, repo, r.version)
	data, err := get(r.manifestURL)
	if err != nil {
		return err
	}
	r.manifestText = string(data)
	if r.manifest, err = releasemanifest.Parse(data); err != nil {
		return err
	}
	if r.manifest.Version != r.version {
		return fmt.Errorf("the manifest of %s is for %q", r.version, r.manifest.Version)
	}
	return nil
}

// checkBinary compares a file with the digest that the release's manifest gives
// for command.
func checkBinary(all []serverstage.Manifest, command, file string) error {
	data, err := os.ReadFile(file) //nolint:gosec // A binary that this run installed.
	if err != nil {
		return err
	}
	got := fmt.Sprintf("%x", sha256.Sum256(data))
	for _, m := range all {
		if m.Command != command || m.OS != "linux" || m.Arch != "amd64" {
			continue
		}
		for _, asset := range m.Assets {
			if asset.Name != command {
				continue
			}
			if asset.SHA256 != got {
				return fmt.Errorf("the SHA-256 of %s = %s, want %s, which the release's manifest gives for %s", file, got, asset.SHA256, command)
			}
			return nil
		}
	}
	return fmt.Errorf("the release's manifest has no %s for linux/amd64", command)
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
