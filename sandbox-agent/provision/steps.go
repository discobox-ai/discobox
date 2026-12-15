package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/sandbox-agent/runuser"
)

func (r *Runner) applyFile(feature provisionspec.Feature, step *provisionspec.FileStep) error {
	data, err := os.ReadFile(filepath.Join(feature.Dir, filepath.FromSlash(step.Source)))
	if err != nil {
		return err
	}
	target := r.path(step.Path)
	if step.Merge == provisionspec.MergeJSON {
		r.merge.Lock()
		defer r.merge.Unlock()
		if data, err = mergeJSONFile(target, data); err != nil {
			return fmt.Errorf("merge %s into %s: %w", step.Source, step.Path, err)
		}
	}
	return writeFileAtomic(target, data, fileMode(step.Mode))
}

// restartRunning restarts each of units that is running, on a booted box,
// so it runs on what steps just placed for it: a running unit read its
// drop-ins and files as it started. One not running is left to read them
// when it starts. systemd is reloaded first, since what was placed may be a
// unit's own file, which a restart would otherwise not read. Unless the box is Booted, nothing runs to be restarted.
// They go in one call, so systemd orders them by their dependencies —
// containerd before the dockerd that needs it — and each restarts once
// however many steps configured it.
func (r *Runner) restartRunning(ctx context.Context, out Output, units ...string) error {
	if len(units) == 0 || !r.Booted {
		return nil
	}
	if err := r.systemctl(ctx, out, "daemon-reload"); err != nil {
		return err
	}
	return r.systemctl(ctx, out, append([]string{"try-restart"}, units...)...)
}

// mergeJSONFile is the file at path with patch merged into it
// (provisionspec.MergeJSON). A file there that is not a JSON object is
// refused rather than replaced: it is the box's, and what it says would be
// lost.
func mergeJSONFile(path string, patch []byte) ([]byte, error) {
	with, err := jsonObject(patch)
	if err != nil {
		return nil, fmt.Errorf("the source: %w", err)
	}
	doc := map[string]any{}
	existing, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case len(bytes.TrimSpace(existing)) > 0:
		if doc, err = jsonObject(existing); err != nil {
			return nil, fmt.Errorf("the file there: %w", err)
		}
	}
	merged, err := json.MarshalIndent(mergePatch(doc, with), "", "  ")
	if err != nil {
		return nil, err
	}
	return append(merged, '\n'), nil
}

// jsonObject decodes a JSON object, keeping its numbers as written: a float64
// would round an integer past 2^53.
func jsonObject(data []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, errors.New("not a JSON object")
	}
	if decoder.More() {
		return nil, errors.New("more than one JSON value")
	}
	return object, nil
}

// mergePatch applies patch to doc as RFC 7396 says, in place.
func mergePatch(doc, patch map[string]any) map[string]any {
	for key, value := range patch {
		switch value := value.(type) {
		case nil:
			delete(doc, key)
		case map[string]any:
			into, ok := doc[key].(map[string]any)
			if !ok {
				into = map[string]any{}
			}
			doc[key] = mergePatch(into, value)
		default:
			doc[key] = value
		}
	}
	return doc
}

// applySystemd writes the drop-in first, so a unit enabled in the same step
// is enabled with it. On a running system it reloads the manager, so it sees
// the unit files the feature's earlier steps laid, and starts what it
// enables, as a boot would have: a box provisioned after it booted — every
// delivered box's first boot (ADR 26-10-16-423 §7) — otherwise runs none of
// them until it is restarted. On one that is not running, units are read
// when it boots.
func (r *Runner) applySystemd(ctx context.Context, out Output, feature provisionspec.Feature, step *provisionspec.SystemdStep) error {
	if drop := step.DropIn; drop != nil {
		data, err := os.ReadFile(filepath.Join(feature.Dir, filepath.FromSlash(drop.Source)))
		if err != nil {
			return err
		}
		target := r.path(filepath.Join("/etc/systemd/system", drop.Unit+".d", drop.Name))
		if err := writeFileAtomic(target, data, 0o644); err != nil {
			return err
		}
	}
	if len(step.Mask) > 0 {
		if err := r.systemctl(ctx, out, append([]string{"mask"}, step.Mask...)...); err != nil {
			return err
		}
	}
	if r.Booted && (step.DropIn != nil || len(step.Enable) > 0) {
		if err := r.systemctl(ctx, out, "daemon-reload"); err != nil {
			return err
		}
	}

	if len(step.Enable) > 0 {
		args := []string{"enable"}
		if r.Booted {
			args = append(args, "--now")
		}
		if err := r.systemctl(ctx, out, append(args, step.Enable...)...); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) systemctl(ctx context.Context, out Output, args ...string) error {
	if r.root() != "/" {
		args = append([]string{"--root=" + r.root()}, args...)
	}
	return r.command(ctx, out, "/", nil, "systemctl", args...)
}

// applyGroup makes the group unless it is there. One already there with
// another id is refused rather than renumbered: files are owned by its id.
func (r *Runner) applyGroup(ctx context.Context, out Output, step *provisionspec.GroupStep) error {
	if gid, ok := runuser.LookupGroupID(step.Name); ok {
		if step.GID != nil && int64(*step.GID) != int64(gid) {
			return fmt.Errorf("group %q is already there with gid %d, not %d", step.Name, gid, *step.GID)
		}
		return nil
	}
	args := []string{"--system"}
	if step.GID != nil {
		args = []string{"--gid", strconv.Itoa(*step.GID)}
	}
	return r.command(ctx, out, "/", nil, "groupadd", append(args, step.Name)...)
}

// EnvProfilePath is where an env step's profile script is written. "--"
// joins the two names because neither can hold it, so no two steps share a
// script. The "zz-" sorts it after a box's own profile scripts, which
// /etc/profile sources in name order: one that sets PATH outright, as images
// commonly do, would otherwise drop what the step put on it.
func EnvProfilePath(feature, step string) string {
	return fmt.Sprintf("/etc/profile.d/%s%s--%s.sh", envProfilePrefix, feature, step)
}

const envProfilePrefix = "zz-discobox-"

// pruneEnvProfiles removes a feature's env scripts that none of its steps
// selecting this box writes any more, and their records: a step renamed or
// removed must not leave its environment behind in every login shell. A step
// that became another kind under the same name keeps its record. off removes
// every one, for a feature turned off.
func (r *Runner) pruneEnvProfiles(feature provisionspec.Feature, off bool) error {
	keep := map[string]bool{}
	// A step of another kind now under the name owns the record, which
	// was written for it; only the script goes.
	otherKind := map[string]bool{}
	for _, step := range feature.Spec.Steps {
		if step.Env == nil {
			otherKind[step.Name] = true
		} else if !off && r.Platform.Selects(step.When) {
			keep[r.path(EnvProfilePath(feature.Name, step.Name))] = true
		}
	}
	scripts, err := filepath.Glob(r.path(EnvProfilePath(feature.Name, "*")))
	if err != nil {
		return err
	}
	for _, script := range scripts {
		if keep[script] {
			continue
		}
		if err := os.Remove(script); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		step := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(script), envProfilePrefix+feature.Name+"--"), ".sh")
		if otherKind[step] {
			continue
		}
		if err := r.Records.Forget(feature.Name, step); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) applyEnv(feature provisionspec.Feature, step provisionspec.Step) error {
	return writeFileAtomic(r.path(EnvProfilePath(feature.Name, step.Name)), envProfile(feature.Name, step.Name, step.Env), 0o644)
}

// envProfile is an env step as a script /etc/profile sources: each variable
// exported, and each path directory put on PATH once, the first listed first.
func envProfile(feature, step string, env *provisionspec.EnvStep) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# shellcheck shell=sh # Sourced by /etc/profile, never run.\n")
	fmt.Fprintf(&b, "# Written by Discobox provisioning: feature %s, step %s.\n", feature, step)
	for _, name := range slices.Sorted(maps.Keys(env.Vars)) {
		fmt.Fprintf(&b, "export %s=%s\n", name, shellQuote(env.Vars[name]))
	}
	for _, dir := range slices.Backward(env.Path) {
		quoted := shellQuote(dir)
		fmt.Fprintf(&b, "case \":${PATH}:\" in *:%s:*) ;; *) PATH=%s:\"${PATH}\" ;; esac\n", quoted, quoted)
	}
	if len(env.Path) > 0 {
		b.WriteString("export PATH\n")
	}
	return []byte(b.String())
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Fetch opens url for reading, with its length, or -1 when it is not known.
type Fetch func(ctx context.Context, url string) (io.ReadCloser, int64, error)

// fetchStall is how long a download may wait for its response, or for its
// next byte, before it is given up: a server that stops sending would
// otherwise hold the run, and every feature after it, for good.
var fetchStall = time.Minute

var fetchClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	ForceAttemptHTTP2:     true,
	TLSHandshakeTimeout:   10 * time.Second,
	ResponseHeaderTimeout: fetchStall,
}}

func httpFetch(ctx context.Context, url string) (io.ReadCloser, int64, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	stalled := time.AfterFunc(fetchStall, func() {
		cancel(fmt.Errorf("GET %s: nothing received for %s", url, fetchStall))
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err == nil {
		var resp *http.Response
		if resp, err = fetchClient.Do(req); err == nil {
			if resp.StatusCode == http.StatusOK {
				return &stallReader{body: resp.Body, ctx: ctx, stalled: stalled, cancel: cancel}, resp.ContentLength, nil
			}
			resp.Body.Close()
			err = fmt.Errorf("GET %s: %s", url, resp.Status)
		}
	}
	stalled.Stop()
	cancel(nil)
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return nil, 0, cause
	}
	return nil, 0, err
}

// stallReader is a response body whose request is canceled once no byte has
// arrived for fetchStall.
type stallReader struct {
	body    io.ReadCloser
	ctx     context.Context
	stalled *time.Timer
	cancel  context.CancelCauseFunc
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.body.Read(p)
	if n > 0 {
		s.stalled.Reset(fetchStall)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		if cause := context.Cause(s.ctx); cause != nil {
			return n, cause
		}
	}
	return n, err
}

func (s *stallReader) Close() error {
	s.stalled.Stop()
	err := s.body.Close()
	s.cancel(nil)
	return err
}

// applyDownload fetches this architecture's file beside its path and moves it
// into place only once its sha256 matches, so a failed or tampered fetch
// leaves what was there. It counts what it copies into its progress, of the
// response's length when it has one.
func (r *Runner) applyDownload(ctx context.Context, progress *stepProgress, step *provisionspec.DownloadStep) error {
	download, ok := step.Arch[r.Platform.Arch]
	if !ok {
		return fmt.Errorf("download names nothing for %s", r.Platform.Arch)
	}
	fetch := r.Fetch
	if fetch == nil {
		fetch = httpFetch
	}
	body, length, err := fetch(ctx, download.URL)
	if err != nil {
		return err
	}
	defer body.Close()
	counted := &downloadCount{progress: progress, detail: "downloading " + downloadName(download.URL), total: max(length, 0)}
	counted.report()
	target := r.path(step.Path)
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	staged, err := fsdurable.Create(target, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = staged.Discard() }()
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(staged, hash, counted), body)
	if err == nil {
		err = staged.Chmod(fileMode(step.Mode))
	}
	if err != nil {
		return fmt.Errorf("download %s: %w", download.URL, err)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != download.SHA256 {
		return fmt.Errorf("download %s: sha256 is %s, want %s", download.URL, got, download.SHA256)
	}
	if step.Unpack != nil {
		// Read from where it was staged, and never put in place: what is
		// put in place is what it unpacks to, synced by unpackInPlace.
		if err := unpackInPlace(staged.Name(), target, *step.Unpack); err != nil {
			return fmt.Errorf("download %s: %w", download.URL, err)
		}
		return fsdurable.SyncDir(dir)
	}
	// Durable before the step's record is: a record that outlived the file
	// it vouches for would skip the step for good.
	return staged.Commit()
}

// downloadCount reports a download's bytes as they are copied.
type downloadCount struct {
	progress *stepProgress
	detail   string
	done     int64
	total    int64
}

func (c *downloadCount) Write(p []byte) (int, error) {
	c.done += int64(len(p))
	c.report()
	return len(p), nil
}

func (c *downloadCount) report() {
	c.progress.report(&provisionspec.Progress{Detail: c.detail, Done: c.done, Total: c.total})
}

// downloadName is what a download's progress calls it: the URL's host and
// the last segment of its path, never its query, which may carry a token.
func downloadName(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return "a file"
	}
	if base := path.Base(parsed.Path); base != "." && base != "/" {
		return base + " from " + parsed.Host
	}
	return parsed.Host
}

// applyPackages installs a Debian family box's packages, the list its
// distribution names (PackagesStep.For), refreshing the
// package lists once per run. Its caller holds the apt lock, which features
// provisioning at once share. A configuration file already at a package's
// path is kept, never asked about: it is the box's, or a feature's that was
// provisioned before the package arrived, and there is nobody to answer.
func (r *Runner) applyPackages(ctx context.Context, out Output, progress *stepProgress, step *provisionspec.PackagesStep) error {
	packages, ok := step.For(r.Platform.ID, r.Platform.IDLike)
	if !ok {
		return fmt.Errorf("packages: no list for %s", r.Platform.ID)
	}
	if r.packagesSatisfied(ctx, packages) {
		return nil
	}
	env := aptNoninteractive
	if err := r.recoverApt(ctx, out); err != nil {
		return err
	}
	if !r.aptUpdated {
		progress.report(&provisionspec.Progress{Detail: "updating package lists"})
		if err := r.command(ctx, out, "/", env, "apt-get", "update", "--error-on=any"); err != nil {
			return err
		}
		r.aptUpdated = true
	}
	progress.report(nil)
	args := append([]string{"install", "-y", "--no-install-recommends"}, aptKeepConfiguration...)
	if progressEnv := progress.env(); len(progressEnv) > 0 {
		// apt's machine-readable progress, on fd 3, appended to the step's
		// progress file, which reads apt's lines as they are.
		return r.command(ctx, out, "/", slices.Concat(env, progressEnv), "/bin/sh",
			append([]string{"-c", aptWithStatus, "sh", "-o", "APT::Status-Fd=3"}, append(args, packages...)...)...)
	}
	return r.command(ctx, out, "/", env, "apt-get", append(args, packages...)...)
}

// aptWithStatus runs apt-get with its arguments and fd 3 appending to the
// step's progress file.
const aptWithStatus = `exec apt-get "$@" 3>>"$` + provisionspec.ProgressEnv + `"`

// packagesSatisfied checks the actual dpkg database, even when a step has a
// matching record. Query under the apt lock so another feature cannot change
// package state between this check and the decision to install. Unavailable or
// ambiguous query results take the ordinary apt path.
func (r *Runner) packagesSatisfied(ctx context.Context, packages []string) bool {
	for _, requirement := range packages {
		name, version, pinned := strings.Cut(requirement, "=")
		var out bytes.Buffer
		if err := r.command(ctx, outputTo(&out), "/", nil, "dpkg-query",
			"--admindir="+r.path("/var/lib/dpkg"), "--show",
			"--showformat=${Status}\t${Version}\n", name); err != nil {
			return false
		}
		status, installed, ok := strings.Cut(strings.TrimSpace(out.String()), "\t")
		state := strings.Fields(status)
		if !ok || len(state) != 3 || state[1] != "ok" || state[2] != "installed" || installed == "" || strings.ContainsAny(installed, "\n\t") {
			return false
		}
		if pinned && r.command(ctx, outputTo(io.Discard), "/", nil, "dpkg", "--compare-versions", installed, "eq", version) != nil {
			return false
		}
	}
	return true
}

func fileMode(mode string) os.FileMode {
	if mode == "" {
		return 0o644
	}
	parsed, err := strconv.ParseUint(mode, 8, 32)
	if err != nil {
		return 0o644
	}
	return os.FileMode(parsed)
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// recoverApt repairs what a previous boot cut off mid-transaction, before
// any apt work: it finishes configuration dpkg left interrupted, then has apt
// read its package lists. A list a machine that died during an update left
// cut short or empty is one apt keeps as current and fails to parse on every
// later run; when apt names a file of its lists as the one it cannot read,
// the lists and the caches built from them are removed, so the update that
// follows fetches them whole. The read is apt's own parse, in memory: it
// writes no cache and takes no lock, so it cannot fail for want of either.
// Any other failure is left for the step's own apt to report. When dpkg
// cannot finish on its own (a stop mid-unpack left a package half-installed,
// which only a reinstall repairs), apt repairs it (repairDpkg). The caller
// holds apt through recovery and the package work that follows.
func (r *Runner) recoverApt(ctx context.Context, out Output) error {
	configured := r.configureDpkg(ctx, out)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.recoverAptLists(ctx, out); err != nil {
		return err
	}
	if configured == nil {
		return nil
	}
	if err := r.repairDpkg(ctx, out); err != nil {
		return fmt.Errorf("recover interrupted dpkg: %w", err)
	}
	return nil
}

// aptNoninteractive is the environment of provisioning's dpkg and apt:
// nobody is there to answer a question.
var aptNoninteractive = []string{"DEBIAN_FRONTEND=noninteractive"}

// aptKeepConfiguration has the dpkg that apt runs keep a configuration file
// already at a package's path (applyPackages), as configureDpkg's own dpkg
// does.
var aptKeepConfiguration = []string{"-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold"}

// configureDpkg finishes the configuration of every package dpkg left
// unpacked or half-configured, keeping configuration files already there.
func (r *Runner) configureDpkg(ctx context.Context, out Output) error {
	return r.command(ctx, out, "/", aptNoninteractive, "dpkg", "--force-confdef", "--force-confold", "--configure", "-a")
}

// repairDpkg repairs what dpkg --configure -a could not: a package a stop
// mid-unpack left half-installed, or one dpkg marked as needing reinstalling,
// leaves the packages depending on it unconfigurable at every run. apt
// fetches such a package's archive but, asked only to fix what is broken,
// does not reinstall it, so recovery names each one to reinstall
// (reinstallRequired), with the lists refreshed for apt to find its archive
// and apt fixing the dependencies it left broken, but never by removing a
// package: a repair that would remove one fails instead, as a configure
// failing for any other reason (a maintainer script that cannot finish)
// fails the step rather than losing software. What dpkg says after that
// decides: a failure of the update or of apt is logged and the final
// configure reports whether anything is left.
func (r *Runner) repairDpkg(ctx context.Context, out Output) error {
	fmt.Fprintln(out.Notes, "dpkg cannot finish the interrupted installation; repairing it with apt")
	if !r.aptUpdated {
		if err := r.command(ctx, out, "/", aptNoninteractive, "apt-get", "update", "--error-on=any"); err != nil {
			fmt.Fprintf(out.Notes, "update package lists to repair dpkg: %v\n", err)
		} else {
			r.aptUpdated = true
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	args := append([]string{"install", "-y", "--fix-broken", "--no-remove"}, aptKeepConfiguration...)
	if reinstall := r.reinstallRequired(ctx, out); len(reinstall) > 0 {
		args = append(append(args, "--reinstall"), reinstall...)
	}
	if err := r.command(ctx, out, "/", aptNoninteractive, "apt-get", args...); err != nil {
		fmt.Fprintf(out.Notes, "repair interrupted installation with apt: %v\n", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.configureDpkg(ctx, out)
}

// reinstallRequired names the packages only a reinstall repairs: those dpkg
// left half-installed, or flagged as needing reinstalling, that the box
// wants installed. One a stop cut off mid-removal (selected deinstall or
// purge) is not brought back. A query that fails names none, leaving apt's
// fix of broken dependencies alone.
func (r *Runner) reinstallRequired(ctx context.Context, out Output) []string {
	var listed bytes.Buffer
	if err := r.command(ctx, outputTo(&listed), "/", nil, "dpkg-query",
		"--admindir="+r.path("/var/lib/dpkg"), "--show",
		"--showformat=${binary:Package}\t${Status}\n"); err != nil {
		fmt.Fprintf(out.Notes, "list packages to reinstall: %v\n", err)
		return nil
	}
	var reinstall []string
	for line := range strings.Lines(listed.String()) {
		name, status, ok := strings.Cut(strings.TrimSpace(line), "\t")
		// Status is "<want> <error flag> <state>".
		state := strings.Fields(status)
		if !ok || name == "" || len(state) != 3 || state[0] != "install" && state[0] != "hold" {
			continue
		}
		if state[1] == "reinstreq" || state[2] == "half-installed" {
			reinstall = append(reinstall, name)
		}
	}
	return reinstall
}

// recoverAptLists has apt parse its package lists, and removes them when
// apt names one of them as what it cannot read (recoverApt).
func (r *Runner) recoverAptLists(ctx context.Context, out Output) error {
	var read bytes.Buffer
	readOut := Output{Stdout: io.MultiWriter(out.Stdout, &read), Stderr: io.MultiWriter(out.Stderr, &read), Notes: out.Notes}
	if r.command(ctx, readOut, "/", nil, "apt-cache", aptListsRead...) == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !strings.Contains(read.String(), aptLists+"/") {
		return nil
	}
	fmt.Fprintln(out.Notes, "apt cannot read its package lists; removing them to fetch them again")
	if err := r.removeAptLists(); err != nil {
		return fmt.Errorf("remove unreadable apt package lists: %w", err)
	}
	r.aptUpdated = false
	return nil
}

// aptLists is where apt keeps the package lists it fetched.
const aptLists = "/var/lib/apt/lists"

// aptListsRead has apt-cache parse every package list into a cache built in
// memory and thrown away, without the lock writing one would take.
var aptListsRead = []string{"-o", "Debug::NoLocking=true", "-o", "Dir::Cache::pkgcache=", "-o", "Dir::Cache::srcpkgcache=", "gencaches"}

// removeAptLists removes apt's package lists, all but its lock file, and the
// binary caches apt builds from them. apt makes its download directory again
// as it updates. A removal a crash undoes is made again by the next run.
func (r *Runner) removeAptLists() error {
	lists := r.path(aptLists)
	entries, err := os.ReadDir(lists)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == "lock" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(lists, entry.Name())); err != nil {
			return err
		}
	}
	for _, cache := range []string{"pkgcache.bin", "srcpkgcache.bin"} {
		if err := os.Remove(r.path("/var/cache/apt/" + cache)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
