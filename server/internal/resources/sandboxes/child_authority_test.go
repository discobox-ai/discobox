package sandboxes

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// authorityReads counts the reads of the authority notifications on db. Call
// it before anything is held: a callback cannot be registered during a query.
func authorityReads(t *testing.T, db *gorm.DB) *atomic.Int64 {
	t.Helper()
	n := new(atomic.Int64)
	if err := db.Callback().Query().Before("gorm:query").Register("test:count_authority_reads", func(tx *gorm.DB) {
		if tx.Statement.Table == "child_authority_versions" {
			n.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func holdChild(t *testing.T, service *Service, authority store.ChildAuthority) context.Context {
	t.Helper()
	versions, err := service.store.ChildAuthorityVersions(t.Context(), []store.ChildAuthority{authority})
	if err != nil {
		t.Fatal(err)
	}
	ctx, release := service.childHolds.Hold(context.Background(), childHold{authority: authority, version: versions[authority]})
	t.Cleanup(release)
	return ctx
}

func waitHoldEnded(held context.Context, t *testing.T, want error) {
	t.Helper()
	select {
	case <-held.Done():
		if cause := context.Cause(held); !errors.Is(cause, want) {
			t.Fatalf("ended with %v, want %v", cause, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("still held, want it ended with %v", want)
	}
}

// Every open child request is rechecked by one read, however many are open,
// and a change ends only the requests that depend on it.
func TestOpenChildRequestsShareOneRecheck(t *testing.T) {
	service, _, db := attachWaitFixture(t)
	reads := authorityReads(t, db.Write)
	const open = 50
	var requests []context.Context
	for range open {
		requests = append(requests, holdChild(t, service, store.ChildAuthority{ProjectID: "project-1", CallerID: "lead", TargetID: "sb-1"}))
	}
	survivor := holdChild(t, service, store.ChildAuthority{ProjectID: "project-1", CallerID: "lead", TargetID: "sb-2"})

	reads.Store(0)
	start := time.Now()
	time.Sleep(5 * childRecheckInterval)
	got, elapsed := reads.Load(), time.Since(start)
	// One more than the ticks that fit: one can be due already.
	if most := int64(elapsed/childRecheckInterval) + 1; got == 0 || got > most {
		t.Errorf("%d reads in %s for %d open requests, want between 1 and %d", got, elapsed, open+1, most)
	}

	if err := db.Write.Model(&model.Sandbox{}).Where("id = ?", "sb-1").Update("discobox_api", true).Error; err != nil {
		t.Fatal(err)
	}
	for _, request := range requests {
		waitHoldEnded(request, t, errChildAuthorityChanged)
	}
	if survivor.Err() != nil {
		t.Error("a change to one child ended a request to another")
	}
}

// A recheck that cannot be read ends every request it was for.
func TestAnUnreadableRecheckEndsChildRequests(t *testing.T) {
	service, _, db := attachWaitFixture(t)
	held := holdChild(t, service, store.ChildAuthority{ProjectID: "project-1", CallerID: "lead", TargetID: "sb-1"})
	if err := db.Write.Exec("DROP TABLE child_authority_versions").Error; err != nil {
		t.Fatal(err)
	}
	waitHoldEnded(held, t, errChildAuthorityUnknown)
}
