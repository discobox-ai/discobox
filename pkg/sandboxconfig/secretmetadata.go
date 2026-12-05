package sandboxconfig

// SecretMetadata is what a bound credential was recorded to be, without being
// it: the scopes its grant carries and the plan it belongs to (ADR
// 26-12-03-730). A harness that reads its login from a file may need them
// beside the sentinel: Claude Code takes a file-read OAuth token for
// inference only when the file names its scopes.
type SecretMetadata struct {
	Scopes           []string `json:"scopes,omitempty"`
	SubscriptionType string   `json:"subscriptionType,omitempty"`
}

// SecretMetadataFile is where the sandbox agent writes the runtime config's
// SecretMetadata, variable to SecretMetadata, beside the secret environment
// in /run/discobox/secrets/secrets.json: root-owned, read by the agent alone.
const SecretMetadataFile = "/run/discobox/secrets/metadata.json" //nolint:gosec // A path, not a credential.
