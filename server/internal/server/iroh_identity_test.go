package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/irohd"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// Every server has a peer ID, whatever it listens on (ADR 0117): one that
// listens only on http loads the identity an iroh listener would use, keeps it
// across restarts in its database (ADR 26-11-24-664), and sets up nothing for
// iroh.
func TestConfigureIrohGivesEveryServerAPeerID(t *testing.T) {
	ctx := t.Context()
	db := newAppTestDB(ctx, t)
	keys := store.New(db.Write, db.Read)
	dataDir := t.TempDir()

	admission, id, watch, err := configureIroh(ctx, keys, nil, nil, dataDir, nil, config.IrohSettings{})
	if err != nil {
		t.Fatalf("configureIroh() error = %v", err)
	}
	if id == (endpoint.IrohID{}) {
		t.Fatal("a server with no iroh endpoint has no peer ID")
	}
	if admission != nil || watch != nil {
		t.Fatal("a server with no iroh endpoint set one up")
	}
	if _, err := keys.GetServerState(ctx, irohd.EndpointKeyStateKey); err != nil {
		t.Fatalf("the identity key was not stored: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "iroh_endpoint_key")); !os.IsNotExist(err) {
		t.Fatalf("the identity key was written to the data directory: %v", err)
	}

	_, again, _, err := configureIroh(ctx, keys, nil, nil, dataDir, nil, config.IrohSettings{})
	if err != nil {
		t.Fatalf("configureIroh() again error = %v", err)
	}
	if again != id {
		t.Fatalf("peer ID after a restart = %s, want %s", again, id)
	}
}

// The iroh endpoints bind once the identity is read; every other endpoint
// binds before the database opens (ADR 26-11-24-664 §3).
func TestSplitIrohEndpoints(t *testing.T) {
	others, iroh := splitIrohEndpoints([]string{"unix:///tmp/discobox.sock", "iroh://", "http://127.0.0.1:8080"})
	if len(others) != 2 || others[0] != "unix:///tmp/discobox.sock" || others[1] != "http://127.0.0.1:8080" {
		t.Fatalf("others = %q", others)
	}
	if len(iroh) != 1 || iroh[0] != "iroh://" {
		t.Fatalf("iroh = %q", iroh)
	}
}
