// Package harness defines coding-harness contracts and built-in drivers.
package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/pkg/hostscope"
	"github.com/discobox-ai/discobox/pkg/modelusage"
)

const (
	// ImageLabel is the OCI image-config label containing the JSON-encoded,
	// non-secret image metadata (env, volumes, and the harness contract) used
	// when a harness image is registered.
	ImageLabel = "io.discobox.image.v1"

	// ReclaimLabel marks an image as one Discobox built and may therefore
	// delete once nothing uses it (ADR 0040). It is set by the Docker
	// driver's sandbox base image, whose image config is also what carries
	// it across a pull — a label cannot be added to an image after it arrives
	// — and a pool sets it on the snapshots it commits. No bundle carries it.
	ReclaimLabel      = "io.discobox.reclaimable.v1"
	ReclaimLabelValue = "true"

	// RunCommand is the command a harness image is expected to install on PATH,
	// and the one the runtime types when the image declares no override
	// (ADR 0086 §3). The base image ships it as a shim that execs nothing, so
	// an image installing no agent lands the user at a clean prompt.
	//
	// It is safe to type a command the image may not have because a harness
	// command is typed into a login shell rather than executed as argv
	// (ADR 0027): the shell reports what it could not find and hands back a
	// live prompt, so a wrong guess costs a line of output, not the terminal.
	//
	// Nothing follows it on the typed line but ResumeFlag: the box's prompt
	// is a file the agent writes and names in DISCOBOX_PROMPT_FILE, which a
	// wrapper reads with discobox-harness-prompt (ADR 26-12-01-209). An
	// argument is capped at 128 KiB, and a prompt is whatever a person
	// pasted.
	RunCommand = "discobox-harness-run"

	// ResumeFlag marks a relaunch — a terminal returning after its sandbox
	// stopped, or a revive in place (ADR 0038). What it means for the wrapped
	// agent is the wrapper's business: `--continue` for Claude Code, `resume
	// --last` for Codex, and nothing at all for an agent with no resume story.
	ResumeFlag = "--resume"
)

// Image describes the immutable harness behavior baked into one sandbox
// image. It is the harness sub-object of the ImageMetadata payload projected
// into ImageLabel, so the control plane can validate an image without
// downloading its filesystem layers. There is no separate baked-in file —
// image.json is only the build-time authoring source for the label.
type Image struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Presentation is how a client shows the harness: its description,
	// vendor, icon, accent color and homepage, inline beside name.
	Presentation
	RunCommand      []string `json:"runCommand"`
	RelaunchCommand []string `json:"relaunchCommand,omitempty"`
	Files           []File   `json:"files,omitempty"`
	Secrets         []Secret `json:"secrets,omitempty"`
	// Declaration is the files the harness reads a login from
	// (credentialFiles, credentialSettings): the documents of Files whose
	// {"$secret": NAME} leaves a box resolves to its sentinels (ADR
	// 26-12-18-506 §2). Every other file is literal.
	harnesscred.Declaration
	// Providers are the credential providers the harness signs in to (ADR
	// 26-12-15-359 §1): what a client outside any box signs in with, and
	// where each login may be sent. Never sent to a pool.
	Providers []Provider `json:"providers,omitempty"`
	// SignInOptional is whether the harness works with no login, though it
	// declares secrets or providers (ADR 26-12-22-640 §1). Without it, a
	// launch on a harness that has no login offers a sign-in or warns.
	SignInOptional bool `json:"signInOptional,omitempty"`
	// EgressHosts are the destinations the harness needs to work at all — its
	// model API, chiefly — in the egress allow-entry form ("api.anthropic.com",
	// "*.example.com"). They join the harness level's allow list of every
	// restricted discobox on it, and never restrict anything themselves
	// (ADR 26-10-01-032 §3).
	EgressHosts []string `json:"egressHosts,omitempty"`
	// Usage is where the harness's model traffic carries a provider's usage,
	// and in which format (ADR 26-12-01-953 §3): the routes on which the pool
	// proxy reads what each response consumed. A harness that declares none
	// shows no tokens.
	Usage []modelusage.Route `json:"usage,omitempty"`
	// Hooks is what the image's own hook wiring publishes (ADR 26-12-01-879
	// §1). nil is undeclared — a bundle from before the field, or one
	// Discobox did not build — and `wait --until` checks nothing against it.
	Hooks *ImageHooks `json:"hooks,omitempty"`
}

// ImageHooks is the hook events a harness's wiring publishes, and the
// provider it publishes them under (`discobox-hook-publish --provider`), which
// is what a hook's canonical name is looked up by (CanonicalHookEvent). The
// provider need not be the harness's ID: codex's ID is "codex", and its hooks
// publish as "codex-cli".
type ImageHooks struct {
	Provider string `json:"provider,omitempty"`
	// Events is never nil once declared: an empty list is a harness that
	// publishes no hook, as shell.
	Events []string `json:"events"`
}

// retiredImageKeys are harness keys a bundle once declared for a flow that
// is removed, each with why. A bundle still declaring one is refused rather
// than having it silently ignored: its author expects something that no
// longer happens.
var retiredImageKeys = map[string]string{
	// The configure command and its ports (ADR 26-11-02-152 §2).
	"config": "the configure command is retired: a harness is set up by signing in from a client, or by setting its files and environment",
	// Save-back (ADR 26-12-18-506 §2).
	"saveBack": "save-back is retired: nothing reads a harness's files out of a box. Declare its credentialFiles and credentialSettings in harness itself, and its providers in harness.providers",
}

// UnmarshalJSON refuses a harness declaration that still carries a retired
// key (retiredImageKeys).
func (i *Image) UnmarshalJSON(data []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(retiredImageKeys)) {
		if _, ok := keys[key]; ok {
			return fmt.Errorf("harness declares %q, which is retired: %s", key, retiredImageKeys[key])
		}
	}
	type plain Image
	return json.Unmarshal(data, (*plain)(i))
}

// Definition is a built-in shortcut for registering an included harness.
//
// Bundle is the harness bundle its manifest is read from and every box on it
// applies (ADR 26-10-16-423 §2).
type Definition struct {
	ID     string
	Name   string
	Bundle string
}

// File is a file to write into the harness's home directory when the harness is
// installed.
type File struct {
	Path       string
	Content    string
	CreateOnly bool
}

// UnmarshalJSON rejects retired executable file attributes in bundle metadata.
// A bundle must explicitly adopt literal files rather than silently delivering
// legacy template source as configuration.
func (f *File) UnmarshalJSON(data []byte) error {
	type plain File
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*plain)(f))
}

// Secret declares an environment variable the harness expects, and whether the
// harness needs it to be signed in. Nothing is refused for a missing one: a box
// on a harness with nothing bound starts it signed out, and the person signs in
// there (ADR 26-11-02-152 §1). Required is what the CLI and console show, so a
// person can tell a credential the harness signs in with from an optional one.
//
// OneOfGroup ties a required secret to a set of alternatives: required secrets
// sharing a group are one need, met by any member (e.g. an API key or an OAuth
// token). Ungrouped required secrets are each a need of their own.
// Delivery says how the sandbox hands this credential to the harness. Empty
// (SecretDeliveryEnv) exports Name into the harness's environment. See
// SecretDeliveryFile for the other case.
//
// RejectionScope names the requests that answer for this credential
// (ADR 26-10-13-595). A CLI sends one login to many endpoints, and they do not
// all refuse it for the same reason: an endpoint that turns a live login away
// for what it may do says nothing about whether it has to be signed in again.
// Only what an upstream makes of a request the scope names is taken as a fact
// about the credential, a refusal and an acceptance alike. Empty is every
// request.
//
// Routes are where the harness itself sends this credential (ADR
// 26-10-02-924, ADR 26-10-27-880 §4): a request carrying it must fall on
// one; routes only allow (ADR 26-12-08-015). A route declared in
// the shape before host patterns reads as it was meant (Route).
// Saving a harness change writes them onto the secret it creates; they are the
// image's alone, and a save cannot add to them or change them.
type Secret struct {
	Name           string
	Required       bool
	OneOfGroup     string
	Delivery       string
	RejectionScope []RejectionRule
	Routes         []Route `json:",omitempty"`
}

// RejectionRule is one host of a Secret's RejectionScope, and the paths on it.
type RejectionRule struct {
	// Host covers itself and the hosts beneath it, the way a secret's host
	// binding does (hostscope).
	Host string `json:"host"`
	// Paths are prefixes on a segment boundary: "/v1/messages" covers
	// "/v1/messages" and "/v1/messages/batches", never "/v1/messagesX". The
	// query is not part of the match. Empty is every path on the host.
	Paths []string `json:"paths,omitempty"`
	// Statuses are the statuses besides 401 that mean the upstream refused
	// the credential on a request this rule covers (ADR 26-12-01-379 §1): the
	// proxy retries and reports them as it does a 401, and passes any other
	// through untouched. A 401 always refuses and is never listed. Empty is a
	// 401 alone.
	Statuses []int `json:"statuses,omitempty"`
}

// Validate reports whether the rule names a host and paths a request can be
// matched against, and statuses that can say a credential was refused.
func (r RejectionRule) Validate() error {
	host := strings.ToLower(strings.TrimSpace(r.Host))
	if host == "" {
		// Not a wildcard: an entry that names no host is a scope that names
		// every request, which is what declaring no scope already says.
		return errors.New("a rejectionScope entry requires a host")
	}
	// A host and nothing else. A URL, a port or a path normalizes to a name no
	// destination has, and the scope would then silence every report. A
	// fully qualified name's trailing dot is the host itself, which
	// normalizing drops.
	if strings.ContainsAny(host, "/:@?# \t") || hostscope.Normalize(host) != strings.TrimSuffix(host, ".") {
		return fmt.Errorf("rejectionScope host %q must be a bare host name: no scheme, port or path", r.Host)
	}
	for _, path := range r.Paths {
		if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#") {
			return fmt.Errorf("rejectionScope path %q must be an absolute path with no query", path)
		}
	}
	seen := map[int]bool{}
	for _, status := range r.Statuses {
		switch {
		case status == http.StatusUnauthorized:
			// Listing it would read as if a 401 could be left out.
			return errors.New("rejectionScope status 401 always refuses and is not listed")
		case status == http.StatusProxyAuthRequired, status == http.StatusTooManyRequests:
			// A 407 is about the proxy and a 429 is load: neither is the
			// upstream's view of the credential.
			return fmt.Errorf("rejectionScope status %d does not say the credential was refused", status)
		case status < 400 || status > 499:
			return fmt.Errorf("rejectionScope status %d must be a 4xx", status)
		case seen[status]:
			return fmt.Errorf("rejectionScope status %d is listed twice", status)
		}
		seen[status] = true
	}
	return nil
}

const (
	// SecretDeliveryEnv exports the secret's sentinel as the environment
	// variable the secret names. It is the default and the empty value.
	SecretDeliveryEnv = ""

	// SecretDeliveryFile means the harness reads this credential from a file
	// the harness config installs, and the variable is deliberately **not**
	// exported. The sentinel is still minted and still published to the
	// sandbox's secret map, so a credential document can bind it by name;
	// only the environment export is withheld. A launcher may write the file
	// itself for a binding with no document, as Claude Code's does for
	// CLAUDE_CODE_OAUTH_TOKEN (ADR 26-12-03-730).
	//
	// Withholding it is the point, not a tidiness preference. A CLI that reads
	// both prefers the variable, and a credential arriving that way carries
	// none of the metadata a file does — Claude Code, handed
	// CLAUDE_CODE_OAUTH_TOKEN, finds no `scopes` beside it and limits itself to
	// inference, refusing Remote Control, even when the file beside it says
	// otherwise. Exporting it would silently defeat the file.
	SecretDeliveryFile = "file"
)

type Driver interface {
	ID() string
	// Definition returns the harness's built-in harness-config template.
	Definition() Definition
}
