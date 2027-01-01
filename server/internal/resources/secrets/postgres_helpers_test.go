package secrets_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	resourcesecrets "github.com/discobox-ai/discobox/server/internal/resources/secrets"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// postgresSchemaService is a secrets service on a schema of its own in the
// Postgres DISCOBOX_TEST_POSTGRES_DSN names, dropped when the test ends, and
// a handle on the same schema for waitForLockWaiter.
func postgresSchemaService(t *testing.T, name string) (*resourcesecrets.Service, *store.Store, *database.DB) {
	t.Helper()
	dsn := os.Getenv("DISCOBOX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DISCOBOX_TEST_POSTGRES_DSN for real row-lock races")
	}
	admin, err := database.New(database.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("%s_%d", name, time.Now().UnixNano())
	if err := admin.Write.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Write.Exec("DROP SCHEMA " + schema + " CASCADE") })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	scoped := dsn + sep + "search_path=" + schema
	svc, st := newAgentCredentialService(t, scoped)
	watcher, err := database.New(database.Config{DSN: scoped})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { watcher.Close() })
	return svc, st, watcher
}

// waitForLockWaiter reports whether a query containing text is seen waiting
// on a lock within five seconds, in a transaction that has a lock on one of the
// tables of the schema admin is opened on. Other tests use the same server.
func waitForLockWaiter(t *testing.T, admin *database.DB, text string) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var count int64
		if err := admin.Read.Raw(`SELECT count(*) FROM pg_stat_activity a
			WHERE a.wait_event_type = 'Lock' AND a.query LIKE ? AND EXISTS (
				SELECT 1 FROM pg_locks l
				JOIN pg_class c ON c.oid = l.relation
				JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE l.pid = a.pid AND l.granted AND n.nspname = current_schema())`, "%"+text+"%").Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count > 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// lockSecretRow locks a secret as an edit of it does, and reads it.
func lockSecretRow(txStore *store.Store, secretID string) (*model.Secret, error) {
	ctx := context.Background()
	if err := txStore.LockSecrets(ctx, "project-1", store.SecretLocks{SecretIDs: []string{secretID}}); err != nil {
		return nil, err
	}
	return txStore.GetSecret(ctx, "project-1", secretID)
}
