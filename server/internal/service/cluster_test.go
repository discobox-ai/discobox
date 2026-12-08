package service_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/database"
)

// testCluster is a service's server, alone on a lease table of its own: the
// leases a test's services take are never contended.
func testCluster(t *testing.T) *cluster.Member {
	t.Helper()
	db, err := database.New(database.Config{DSN: "sqlite3://" + filepath.ToSlash(filepath.Join(t.TempDir(), "leases.db"))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := cluster.Migrate(db.Write); err != nil {
		t.Fatal(err)
	}
	member, err := cluster.Join(context.Background(), db.Write, cluster.Options{SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(member.Leave)
	return member
}
