package server

import (
	"context"
	"strings"
	"testing"

	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/irohd"
	"github.com/discobox-ai/discobox/server/internal/sshd"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// The check the move runs before committing opens the server's three
// private keys as their owners wrote them, and fails with a keyring that did
// not seal them.
func TestCheckSealedValuesOpensTheServerKeys(t *testing.T) {
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	keyringFor := func(key string) *encryption.Keyring {
		t.Helper()
		k, err := encryption.New(ctx, config.EncryptionSettings{
			Provider: config.EncryptionLocal,
			Local:    config.LocalEncryptionSettings{Key: key},
		}, store.NewEncryptionKeys(db.Write, db.CurrentRead()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(k.Close)
		return k
	}
	newKey := func() string {
		t.Helper()
		key, err := encryption.GenerateLocalKey()
		if err != nil {
			t.Fatal(err)
		}
		return key
	}

	none, err := checkSealedValues(ctx, db.Write, nil)
	if err != nil || none.keys != 0 {
		t.Fatalf("check with no keys stored = %+v, %v", none, err)
	}

	keyring := keyringFor(newKey())
	st := store.New(db.Write, db.Read, store.WithKeyring(keyring))
	dataDir := t.TempDir()
	if _, err := irohd.LoadOrCreateEndpointKey(ctx, st, keyring, dataDir); err != nil {
		t.Fatal(err)
	}
	if _, err := sshd.LoadOrCreateHostKey(ctx, st, keyring, dataDir); err != nil {
		t.Fatal(err)
	}
	if _, err := poolagentauth.NewManager(st, keyring).IssuerKey(ctx); err != nil {
		t.Fatal(err)
	}

	report, err := checkSealedValues(ctx, db.Write, keyring)
	if err != nil {
		t.Fatal(err)
	}
	if report.keys != 3 || report.keysSealed != 3 {
		t.Fatalf("checked %+v; want the three keys found and sealed", report)
	}
	if _, err := checkSealedValues(ctx, db.Write, keyringFor(newKey())); err == nil {
		t.Fatal("the keys opened with a keyring that did not seal them")
	}
	if _, err := checkSealedValues(ctx, db.Write, nil); err == nil {
		t.Fatal("the keys opened with no provider")
	}
}

// The DSN printed hides its password wherever a PostgreSQL DSN carries one,
// and says it did.
func TestRedactDSNHidesThePassword(t *testing.T) {
	for dsn, want := range map[string]struct {
		shown  string
		hidden bool
	}{
		"postgres://u:secret@db:5432/d?sslmode=require":     {"postgres://u:xxxxx@db:5432/d?sslmode=require", true},
		"postgres://u@db/d?password=secret&sslmode=disable": {"postgres://u@db/d?password=xxxxx&sslmode=disable", true},
		"postgres://u@db/d":              {"postgres://u@db/d", false},
		"host=db user=u password=secret": {"<the target DSN>", true},
		"postgres://u:se%zzcret@db/d":    {"<the target DSN>", true},
	} {
		shown, hidden := redactDSN(dsn)
		if shown != want.shown || hidden != want.hidden || strings.Contains(shown, "secret") {
			t.Errorf("redactDSN(%q) = %q, %v; want %q, %v", dsn, shown, hidden, want.shown, want.hidden)
		}
	}
}
