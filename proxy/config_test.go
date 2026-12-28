package proxy

import "testing"

func TestConfigValidate(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	cfg.ListenAddress = "not-an-address"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid listen address error")
	}

	cfg = DefaultConfig()
	cfg.Cache.Enabled = true
	cfg.Cache.MaxSizeBytes = 0
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid cache config error")
	}
}

func TestSSHOnlySecretClientIsValid(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Secrets.Clients = []SecretClient{{ClientID: "sandbox", SSHHandles: map[string]string{"ssh-handle": "sbd-1"}}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate SSH-only client: %v", err)
	}
	cfg.Secrets.Clients[0].SSHHandles = map[string]string{"": "sbd-1"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("empty SSH handle was accepted")
	}
}
