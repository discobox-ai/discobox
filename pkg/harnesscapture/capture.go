// Package harnesscapture defines the versioned protocol between a harness's
// capture commands, the sandbox that observes them, and the control plane that
// accepts a user's save. Secret-bearing objects must never be logged or sent to
// a client; Preview is the public projection.
package harnesscapture

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/pkg/secretroute"
)

const Version = 1
const MaxBytes = 2 << 20
const ScopeRead = "harness-config:read"
const ScopeCapture = "harness-config:capture"
const ScopeWrite = "harness-config:write"

// Definition is registered from bundle metadata, never from a sandbox export.
type Definition struct {
	Version            int        `json:"version"`
	Watch              []string   `json:"watch"`
	ExportCommand      []string   `json:"exportCommand"`
	HandoffCommand     []string   `json:"handoffCommand"`
	Providers          []Provider `json:"providers"`
	Settings           []Setting  `json:"settings"`
	CredentialSettings []Setting  `json:"credentialSettings,omitempty"`
	CredentialFiles    []string   `json:"credentialFiles,omitempty"`
}

type Provider struct {
	ID               string   `json:"id"`
	EnvName          string   `json:"envName"`
	MultipleAccounts bool     `json:"multipleAccounts,omitempty"`
	Types            []string `json:"types"`
	Host             string   `json:"host,omitempty"`
	OAuth            *OAuth   `json:"oauth,omitempty"`
	// SignIn is how a client outside a box starts this provider's login
	// (ADR 26-11-19-641 §2). Independent of OAuth, which is renewal: a
	// provider may declare either, or both naming the same grant.
	SignIn *SignIn `json:"signIn,omitempty"`
	Routes []Route `json:"routes,omitempty"`
	// TypeRoutes overrides the common routes for one delivered credential type.
	TypeRoutes map[string][]Route `json:"typeRoutes,omitempty"`
	// ManualRoutes explains why this provider requires a person-owned secret.
	// Capture must not turn it into an unrestricted managed secret.
	ManualRoutes string `json:"manualRoutes,omitempty"`
}

// CredentialRoutes is authoritative registered policy for the delivered type.
// Legacy providers may omit policy; a manual provider explicitly denies auto capture.
func (p Provider) CredentialRoutes(credentialType string) []Route {
	if p.ManualRoutes != "" {
		return nil
	}
	if routes, ok := p.TypeRoutes[credentialType]; ok {
		return routes
	}
	return p.Routes
}

type OAuth struct {
	TokenURL     string `json:"tokenUrl"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret,omitempty"`
	Encoding     string `json:"encoding,omitempty"`
}

// Route is one place a credential may be sent, as declared by a harness.
type Route secretroute.Route

// UnmarshalJSON also accepts pinned bundles with host-and-prefix allow routes.
func (r *Route) UnmarshalJSON(data []byte) error {
	var legacy struct {
		Host *string `json:"host"`
		Path string  `json:"path"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}
	var route secretroute.Route
	if legacy.Host == nil {
		if err := json.Unmarshal(data, &route); err != nil {
			return err
		}
	} else {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&legacy); err != nil {
			return err
		}
		var err error
		route, err = secretroute.FromLegacy(*legacy.Host, legacy.Path)
		if err != nil {
			return err
		}
	}
	*r = Route(route)
	return nil
}

// Setting identifies a configuration document. Settings preserve all fields
// except Exclude paths (segments support * and ** wildcards). Fields is used
// only for credential-document schemas, whose leaves remain explicitly typed.
type Setting struct {
	Path       string            `json:"path"`
	Format     string            `json:"format"`
	Fields     map[string]string `json:"fields,omitempty"`
	Exclude    []string          `json:"exclude,omitempty"`
	CreateOnly bool              `json:"createOnly,omitempty"`
}

type File struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	CreateOnly bool   `json:"createOnly,omitempty"`
}

// Credential carries newly observed material or a reference to a delivered
// binding. LocalID and Generation identify the exact entry handoff may replace.
type Credential struct {
	Provider   string          `json:"provider"`
	EnvName    string          `json:"envName"`
	Account    string          `json:"account,omitempty"`
	LocalID    string          `json:"localId,omitempty"`
	Generation string          `json:"generation,omitempty"`
	Type       string          `json:"type"`
	Keep       bool            `json:"keep,omitempty"`
	Value      json.RawMessage `json:"value,omitempty"`
}

type Diagnostic struct {
	Path    string `json:"path,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Export struct {
	Version     int          `json:"version"`
	Files       []File       `json:"files"`
	Credentials []Credential `json:"credentials"`
	Diagnostics []Diagnostic `json:"diagnostics,omitempty"`
	// ProtectedPaths cannot be restored while their login is unsupported or
	// incompletely written. The watcher preserves them until the user resolves it.
	ProtectedPaths []string `json:"protectedPaths,omitempty"`
}

// Baseline's revisions name what was delivered, not the latest server state.
type Baseline struct {
	HarnessConfigID string            `json:"harnessConfigId"`
	ConfigRevision  int64             `json:"configRevision"`
	ManifestDigest  string            `json:"manifestDigest"`
	SecretRevisions map[string]string `json:"secretRevisions,omitempty"`
	Files           []File            `json:"files,omitempty"`
	ProjectFiles    []string          `json:"projectFiles,omitempty"`
}

// ExportInput is private input to the bundle-owned command. BaselineOnly asks
// it to normalize delivered files rather than read current settings from disk.
type ExportInput struct {
	KnownSentinels map[string][]string `json:"knownSentinels,omitempty"`
	Reconsider     *ReconsiderInput    `json:"reconsider,omitempty"`
	Version        int                 `json:"version"`
	Definition     Definition          `json:"definition"`
	Baseline       Baseline            `json:"baseline"`
	BaselineOnly   bool                `json:"baselineOnly,omitempty"`
	Sentinels      map[string]string   `json:"sentinels"`
}

// FileChange is one file a candidate writes or removes. A sandbox never sends
// Previous, Shadowed, nor File on a removal. On a preview the control plane
// serves, they are set from its stored configuration so a reviewer sees what
// a save changes, not only what it writes: Previous is the file a box is given
// at the path now, a removal's File is what it falls back to, and Shadowed
// says a person's override holds the path, so a save keeps the change beneath
// it and boxes go on being given the override. None of them is ever applied.
type FileChange struct {
	Path     string `json:"path"`
	Remove   bool   `json:"remove,omitempty"`
	File     *File  `json:"file,omitempty"`
	Previous *File  `json:"previous,omitempty"`
	Shadowed bool   `json:"shadowed,omitempty"`
}

// Candidate is immutable and private. Its ID is random, not a public hash of
// secret material. WriteRevision may advance through explicit reconsideration;
// Baseline continues to describe the content the sandbox actually received.
// These revisions describe snapshots and never gate saving the chosen patch.
type Candidate struct {
	ID              string            `json:"id"`
	Baseline        Baseline          `json:"baseline"`
	WriteRevision   int64             `json:"writeRevision"`
	SecretRevisions map[string]string `json:"secretRevisions,omitempty"`
	Files           []FileChange      `json:"files"`
	Credentials     []Credential      `json:"credentials"`
	Diagnostics     []Diagnostic      `json:"diagnostics,omitempty"`
}

type CredentialPreview struct {
	Provider string `json:"provider"`
	EnvName  string `json:"envName"`
	Account  string `json:"account,omitempty"`
	Type     string `json:"type"`
	// BindingTTLSeconds is how long a save keeps this login bound to the
	// harness config, 0 being forever. The control plane sets it on a pending
	// preview and drops whatever a sandbox sends; absent, nothing is claimed.
	BindingTTLSeconds *int64 `json:"bindingTtlSeconds,omitempty"`
}

type Preview struct {
	CandidateID     string              `json:"candidateId,omitempty"`
	HarnessConfigID string              `json:"harnessConfigId"`
	ConfigRevision  int64               `json:"configRevision"`
	State           string              `json:"state"`
	Files           []FileChange        `json:"files"`
	Credentials     []CredentialPreview `json:"credentials"`
	Diagnostics     []Diagnostic        `json:"diagnostics,omitempty"`
}

// Handoff is delivered only after the server has committed this candidate.
// Files are the accepted credential documents rendered with Sentinels by the
// sandbox, never resolved values from the server.
type Handoff struct {
	Version     int               `json:"version"`
	CandidateID string            `json:"candidateId"`
	Credentials []Credential      `json:"credentials"`
	Files       []File            `json:"files"`
	Sentinels   map[string]string `json:"sentinels"`
}

type HandoffResult struct {
	State string `json:"state"` // applied, local-conflict, retryable-failure
}

var envPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

func HomePath(p string) bool {
	return p != "" && p != "." && !strings.ContainsAny(p, "\\\x00") && !strings.HasPrefix(p, "/") && path.Clean(p) == p && p != ".." && !strings.HasPrefix(p, "../")
}

func (d Definition) Validate() error {
	if d.Version != Version {
		return fmt.Errorf("unsupported capture version %d", d.Version)
	}
	if len(d.Watch) == 0 || len(d.Watch) > 64 {
		return errors.New("capture requires 1 to 64 watch inputs")
	}
	for _, p := range append(slices.Clone(d.Watch), d.CredentialFiles...) {
		if !HomePath(p) {
			return fmt.Errorf("invalid capture path %q", p)
		}
	}
	for _, argv := range [][]string{d.ExportCommand, d.HandoffCommand} {
		if len(argv) == 0 || len(argv) > 32 || !strings.HasPrefix(argv[0], "/") {
			return errors.New("capture commands require an absolute executable path")
		}
		for _, arg := range argv {
			if strings.ContainsRune(arg, 0) {
				return errors.New("capture command contains NUL")
			}
		}
	}
	seen := map[string]bool{}
	for _, p := range d.Providers {
		if p.ID == "" || seen[p.ID] || !envPattern.MatchString(p.EnvName) {
			return errors.New("invalid or duplicate capture provider")
		}
		seen[p.ID] = true
		if p.ManualRoutes != "" && (len(p.Routes) > 0 || len(p.TypeRoutes) > 0) {
			return errors.New("manual endpoint policy cannot declare automatic routes")
		}
		for kind := range p.TypeRoutes {
			if !slices.Contains(p.Types, kind) {
				return errors.New("route policy names an unsupported credential type")
			}
		}
		policies := [][]Route{p.Routes}
		for _, routes := range p.TypeRoutes {
			policies = append(policies, routes)
		}
		for _, routes := range policies {
			for _, route := range routes {
				if _, err := secretroute.Normalize(secretroute.Route(route)); err != nil {
					return errors.New("invalid capture provider route")
				}
			}
		}
		if len(p.Types) == 0 {
			return errors.New("capture provider has no credential types")
		}
		for _, t := range p.Types {
			if t != "token" && t != "oauth" {
				return errors.New("unsupported capture credential type")
			}
		}
		if slices.Contains(p.Types, "oauth") && p.OAuth == nil {
			return errors.New("OAuth capture provider has no refresh definition")
		}
		if p.OAuth != nil {
			u, e := url.Parse(p.OAuth.TokenURL)
			if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || p.OAuth.ClientID == "" {
				return errors.New("invalid OAuth capture provider")
			}
			if p.OAuth.Encoding != "" && p.OAuth.Encoding != "form" {
				return errors.New("unsupported OAuth encoding")
			}
		}
		if p.SignIn != nil {
			if err := p.SignIn.Validate(); err != nil {
				return fmt.Errorf("capture provider %s: %w", p.ID, err)
			}
			// One grant, declared twice: a login a client starts must be
			// one the server can renew, never a second client or token
			// endpoint drifted from the first.
			if p.OAuth != nil && (p.SignIn.ClientID != p.OAuth.ClientID || p.SignIn.TokenURL != p.OAuth.TokenURL) {
				return fmt.Errorf("capture provider %s: sign-in and oauth must name the same clientId and tokenUrl", p.ID)
			}
		}
	}
	for _, setting := range d.Settings {
		if len(setting.Fields) != 0 {
			return errors.New("legacy settings allowlist: refresh the harness bundle metadata")
		}
	}
	seen = map[string]bool{}
	for _, f := range append(slices.Clone(d.Settings), d.CredentialSettings...) {
		if !HomePath(f.Path) || seen[f.Path] {
			return errors.New("invalid or duplicate capture settings path")
		}
		seen[f.Path] = true
		if f.Format != "json" && f.Format != "jsonc" && f.Format != "toml" && f.Format != "yaml" {
			return errors.New("unsupported capture settings format")
		}
		for _, pattern := range f.Exclude {
			if pattern == "" || strings.Contains(pattern, "..") || strings.HasPrefix(pattern, ".") || strings.HasSuffix(pattern, ".") {
				return errors.New("invalid excluded settings path")
			}
		}
		for field, t := range f.Fields {
			if field == "" || strings.Contains(field, "..") {
				return errors.New("invalid capture field")
			}
			if !slices.Contains([]string{"string", "number", "boolean", "string-array", "secret", "placeholder", "secret-or-placeholder", "secret-or-null", "id-token"}, t) {
				return errors.New("unsupported capture field type")
			}
		}
	}
	return nil
}

// NumberedAccount reports whether env is a numbered account of the
// variable base: base, an underscore, and digits (CLAUDE_CODE_OAUTH_TOKEN_2).
// Case matters; a caller that holds names in any case folds both first.
func NumberedAccount(env, base string) bool {
	suffix, ok := strings.CutPrefix(env, base+"_")
	return ok && base != "" && suffix != "" && strings.Trim(suffix, "0123456789") == ""
}

// CredentialVariable returns the variable of declared — the variables a
// harness declares for a credential — that name is, or is a numbered
// account of (NAME_2). Case does not matter: a Windows discobox's variables
// are one name in any case. It decides where a plain value set on a harness
// is refused and never delivered (ADR 26-12-15-359 §4), so it errs toward a
// match: every declared variable counts, multiple accounts or not.
func CredentialVariable(name string, declared []string) (string, bool) {
	upper := strings.ToUpper(name)
	for _, base := range declared {
		if base == "" {
			continue
		}
		if folded := strings.ToUpper(base); upper == folded || NumberedAccount(upper, folded) {
			return base, true
		}
	}
	return "", false
}

func (d Definition) Provider(id, env string) (Provider, bool) {
	for _, p := range d.Providers {
		if p.ID != id {
			continue
		}
		if env == p.EnvName {
			return p, true
		}
		if p.MultipleAccounts && NumberedAccount(env, p.EnvName) {
			return p, true
		}
	}
	return Provider{}, false
}

// Selection is the user's explicit decision after seeing a conflict. Entries
// not selected are left at their remote values; no secret value travels here.
type Selection struct {
	CandidateID        string   `json:"candidateId"`
	KeepFiles          []string `json:"keepFiles"`
	ReplaceCredentials []string `json:"replaceCredentials"`
}

type Reconsideration struct {
	Selection Selection `json:"selection"`
	Current   Baseline  `json:"current"`
}

type Acknowledgment struct {
	Superseded  bool              `json:"superseded,omitempty"`
	CandidateID string            `json:"candidateId"`
	Baseline    Baseline          `json:"baseline"`
	Files       []File            `json:"files"`
	Sentinels   map[string]string `json:"sentinels"`
}

type SaveResult struct {
	CandidateID     string `json:"candidateId"`
	HarnessConfigID string `json:"harnessConfigId"`
	ConfigRevision  int64  `json:"configRevision"`
	State           string `json:"state"`
}

type CandidateRequest struct {
	CandidateID string `json:"candidateId"`
}

// ReconsiderInput asks the harness to reconstruct credential delivery using only
// the explicitly selected immutable credentials and the current server bindings.
type ReconsiderInput struct {
	Candidate          Candidate `json:"candidate"`
	Current            Baseline  `json:"current"`
	ReplaceCredentials []string  `json:"replaceCredentials"`
}
