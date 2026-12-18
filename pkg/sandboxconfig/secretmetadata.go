package sandboxconfig

import (
	"maps"
	"slices"

	"github.com/discobox-ai/discobox/pkg/harnesscapture"
)

// SecretMetadata is what a bound credential was recorded to be, without being
// it: the scopes its grant carries and the plan it belongs to (ADR
// 26-12-03-730). A harness that reads its login from a file may need them
// beside the sentinel: Claude Code takes a file-read OAuth token for
// inference only when the file names its scopes.
type SecretMetadata struct {
	Scopes           []string `json:"scopes,omitempty"`
	SubscriptionType string   `json:"subscriptionType,omitempty"`
	// SignIn is set when the credential is a sign-in that applies to the box.
	// It is sent only to an agent that declares it takes sign-ins.
	SignIn *SecretSignIn `json:"signIn,omitempty"`
}

// SecretMetadataFile is where the sandbox agent writes the runtime config's
// SecretMetadata, variable to SecretMetadata, beside the secret environment
// in /run/discobox/secrets/secrets.json: root-owned, read by the agent alone.
const SecretMetadataFile = "/run/discobox/secrets/metadata.json" //nolint:gosec // A path, not a credential.

// SecretSignIn says a variable's credential is a sign-in a person made from a
// client, which wins over every other login of its provider (ADR
// 26-12-15-359 §3): what the harness's launcher writes it into the CLI's own
// credential file from. It carries no credential.
type SecretSignIn struct {
	// Provider is the provider's id in the harness's bundle.
	Provider string `json:"provider"`
	// Type is the credential's: "token" or "oauth".
	Type string `json:"type"`
	// Claims are the values the sign-in's declaration names beside the token,
	// such as Codex's account ID.
	Claims map[string]string `json:"claims,omitempty"`
	// Displaces are the variables the sign-in displaces: no process is given
	// one, and no credential file an entry that references one.
	Displaces []string `json:"displaces,omitempty"`
}

// Equal reports whether two records say the same.
func (m SecretMetadata) Equal(o SecretMetadata) bool {
	if !slices.Equal(m.Scopes, o.Scopes) || m.SubscriptionType != o.SubscriptionType || (m.SignIn == nil) != (o.SignIn == nil) {
		return false
	}
	return m.SignIn == nil || m.SignIn.Provider == o.SignIn.Provider && m.SignIn.Type == o.SignIn.Type &&
		maps.Equal(m.SignIn.Claims, o.SignIn.Claims) && slices.Equal(m.SignIn.Displaces, o.SignIn.Displaces)
}

// WithoutSignIns is metadata less what it says of sign-ins, for a pool or a
// sandbox agent from before them, which refuses a field it does not know (ADR
// 26-12-15-359 §5). A variable it then says nothing of is left out.
func WithoutSignIns(metadata map[string]SecretMetadata) map[string]SecretMetadata {
	if metadata == nil {
		return nil
	}
	out := make(map[string]SecretMetadata, len(metadata))
	for name, entry := range metadata {
		entry.SignIn = nil
		if len(entry.Scopes) > 0 || entry.SubscriptionType != "" {
			out[name] = entry
		}
	}
	return out
}

// DisplacedVariables are the variables metadata's sign-ins displace, sorted.
func DisplacedVariables(metadata map[string]SecretMetadata) []string {
	var out []string
	for _, entry := range metadata {
		if entry.SignIn != nil {
			out = append(out, entry.SignIn.Displaces...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// HasSignIn reports whether metadata says any variable is a sign-in.
func HasSignIn(metadata map[string]SecretMetadata) bool {
	for _, entry := range metadata {
		if entry.SignIn != nil {
			return true
		}
	}
	return false
}

// Withheld reports whether metadata's sign-ins hold back env from every
// credential document and every login a box would save: it is a sign-in,
// which the harness's launcher writes, one the server said a sign-in
// displaces, or a numbered form (NAME_2) of either (ADR 26-12-15-359 §3).
// The numbered form is the server's own rule, harnesscapture.NumberedAccount,
// so a login the box leaves out is the one the server refuses to save.
func Withheld(metadata map[string]SecretMetadata, env string) bool {
	for name, entry := range metadata {
		if entry.SignIn == nil {
			continue
		}
		for _, base := range append([]string{name}, entry.SignIn.Displaces...) {
			if env == base || harnesscapture.NumberedAccount(env, base) {
				return true
			}
		}
	}
	return false
}
