package poolagentauth

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"

	"github.com/discobox-ai/envelope/pkg/envelopetest"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func TestManagerCreatesTrustKeyAndScopedToken(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(newMemoryStore(), nil)

	publicKeyText, err := manager.EnsureTrustKey(ctx)
	if err != nil {
		t.Fatalf("ensure trust key: %v", err)
	}
	publicKeyBytes, err := base64.StdEncoding.DecodeString(publicKeyText)
	if err != nil {
		t.Fatalf("decode public key: %v", err)
	}
	if len(publicKeyBytes) != ed25519.PublicKeySize {
		t.Fatalf("public key length = %d, want %d", len(publicKeyBytes), ed25519.PublicKeySize)
	}

	signed, err := manager.CreateToken(ctx, TokenClaims{
		ProjectID: "project-1",
		PoolID:    "pool-1",
		SandboxID: "sandbox-1",
		Scopes:    []string{ScopeSandboxRead},
	})
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	publicKey, err := paseto.NewV4AsymmetricPublicKeyFromEd25519(ed25519.PublicKey(publicKeyBytes))
	if err != nil {
		t.Fatalf("paseto public key: %v", err)
	}
	parser := paseto.NewParserForValidNow()
	parser.AddRule(paseto.ForAudience(Audience))
	parsed, err := parser.ParseV4Public(publicKey, signed, nil)
	if err != nil {
		t.Fatalf("parse token: %v", err)
	}
	if projectID, _ := parsed.GetString("project_id"); projectID != "project-1" {
		t.Fatalf("project_id = %q", projectID)
	}
	if poolID, _ := parsed.GetString("pool_id"); poolID != "pool-1" {
		t.Fatalf("pool_id = %q", poolID)
	}
	if sandboxID, _ := parsed.GetString("sandbox_id"); sandboxID != "sandbox-1" {
		t.Fatalf("sandbox_id = %q", sandboxID)
	}
	var scopes []string
	if err := parsed.Get("scopes", &scopes); err != nil {
		t.Fatalf("scopes claim: %v", err)
	}
	if len(scopes) != 1 || scopes[0] != ScopeSandboxRead {
		t.Fatalf("scopes = %#v", scopes)
	}
	// A token that is not for a route into a sandbox carries no use, and the
	// pool agent starts nothing on its word (ADR 26-10-12-711 §2).
	if use, err := parsed.GetString("use"); err == nil {
		t.Fatalf("use = %q on a token minted with none", use)
	}
	marked, err := manager.CreateToken(ctx, TokenClaims{
		ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1",
		Scopes: []string{ScopeSandboxRead}, Use: "action",
	})
	if err != nil {
		t.Fatalf("create marked token: %v", err)
	}
	parsedMarked, err := parser.ParseV4Public(publicKey, marked, nil)
	if err != nil {
		t.Fatalf("parse marked token: %v", err)
	}
	if use, _ := parsedMarked.GetString("use"); use != "action" {
		t.Fatalf("use = %q, want the use the token was minted for", use)
	}
	notBefore, err := parsed.GetTime("nbf")
	if err != nil {
		t.Fatalf("nbf claim: %v", err)
	}
	if time.Until(notBefore) > -4*time.Minute {
		t.Fatalf("not-before was not backdated enough: %v", notBefore)
	}
}

type memoryStore struct {
	state map[string]*model.ServerState
}

func newMemoryStore() *memoryStore {
	return &memoryStore{state: map[string]*model.ServerState{}}
}

func (s *memoryStore) GetServerState(_ context.Context, key string) (*model.ServerState, error) {
	state := s.state[key]
	if state == nil {
		return nil, store.ErrNotFound
	}
	copied := *state
	copied.Value = append(model.RawJSON(nil), state.Value...)
	return &copied, nil
}

func (s *memoryStore) CreateServerState(_ context.Context, state *model.ServerState) error {
	copied := *state
	copied.Value = append(model.RawJSON(nil), state.Value...)
	s.state[state.Key] = &copied
	return nil
}

func (s *memoryStore) UpdateServerState(_ context.Context, state *model.ServerState) error {
	if s.state[state.Key] == nil {
		return store.ErrNotFound
	}
	copied := *state
	copied.Value = append(model.RawJSON(nil), state.Value...)
	s.state[state.Key] = &copied
	return nil
}

// The caller goes to the box and nowhere else: a sandbox agent's token carries
// it whole, one minted for nobody carries no claim, and a pool agent's token
// cannot be given one (ADR 26-12-21-903 §1).
func TestOnlyASandboxAgentTokenNamesItsCaller(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(newMemoryStore(), nil)
	key, err := manager.IssuerKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	publicKey, err := paseto.NewV4AsymmetricPublicKeyFromEd25519(key.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	parser := paseto.NewParserForValidNow()
	parser.AddRule(paseto.ForAudience(SandboxAgentAudience))
	claims := TokenClaims{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1", Scopes: []string{ScopeExecWrite}}

	for _, want := range []execcaller.Caller{
		{},
		{Kind: execcaller.KindSandbox, ID: "sb_2", User: "user-1", Reason: "exec create"},
		{Kind: execcaller.KindUser, ID: "user-1", Credential: execcaller.PeerCredential("p1"), Reason: "exec attach"},
	} {
		claims.Caller = want
		signed, err := manager.CreateSandboxAgentToken(ctx, claims)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.ParseV4Public(publicKey, signed, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got execcaller.Caller
		err = parsed.Get(execcaller.Claim, &got)
		if (err == nil) != want.Known() || got != want {
			t.Errorf("caller claim = %#v, %v; want %#v", got, err, want)
		}
	}
	if _, err := manager.CreateToken(ctx, claims); err == nil {
		t.Error("a pool agent's token was minted with a caller")
	}
}

// An issuer key stored unsealed, before a provider was configured, is sealed
// in the server scope at startup, and is still the same key.
func TestResealSealsAnUnsealedIssuerKey(t *testing.T) {
	ctx := context.Background()
	states := newMemoryStore()
	unsealed := NewManager(states, nil)
	if _, err := unsealed.EnsureTrustKey(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := unsealed.IssuerKey(ctx)
	if err != nil {
		t.Fatal(err)
	}

	key, err := encryption.GenerateLocalKey()
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := encryption.New(ctx, config.EncryptionSettings{
		Provider: config.EncryptionLocal,
		Local:    config.LocalEncryptionSettings{Key: key},
	}, &envelopetest.MemoryStore{})
	if err != nil {
		t.Fatal(err)
	}
	sealed := NewManager(states, keyring)
	for range 2 {
		if err := sealed.Reseal(ctx); err != nil {
			t.Fatalf("Reseal: %v", err)
		}
	}
	issuer, err := sealed.loadIssuer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !encryption.Sealed(issuer.EncryptedPrivateKey) {
		t.Fatalf("issuer key is still %q", issuer.EncryptedPrivateKey[:12])
	}
	after, err := sealed.IssuerKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !before.Equal(after) {
		t.Fatal("the re-sealed issuer key is another key")
	}
	if err := unsealed.Reseal(ctx); err == nil {
		t.Fatal("Reseal without a keyring accepted a sealed issuer key")
	}
}
