package rex

import (
	"encoding/base64"
	"testing"

	"github.com/google/uuid"
)

func TestDataTicketBindsProjectAndUserAndWorksOnce(t *testing.T) {
	backend := &server{tickets: make(map[uuid.UUID]dataTicket)}
	sess := session{ID: "session:primary"}
	owner := user{id: "alice"}
	ctrl := &control{
		server: backend, projectID: "project", user: owner, ctx: t.Context(),
		attached: map[string]bool{sess.ID: true},
	}
	issue := func() uuid.UUID {
		t.Helper()
		reply, failure := ctrl.ticket(sess)
		if failure != nil {
			t.Fatal(failure)
		}
		raw, err := base64.RawURLEncoding.DecodeString(reply["ticket"].(string))
		if err != nil || len(raw) != 16 {
			t.Fatalf("invalid ticket: length = %d, error = %v", len(raw), err)
		}
		return uuid.UUID(raw)
	}

	for _, tc := range []struct {
		name, project string
		user          user
		accepted      bool
	}{
		{"owner", "project", owner, true},
		{"other project", "other", owner, false},
		{"other user", "project", user{id: "bob"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := issue()
			got, accepted := backend.consumeTicket(id, tc.project, tc.user)
			if accepted != tc.accepted || (accepted && got.session.ID != sess.ID) {
				t.Fatalf("consume ticket = (%v, %t), want accepted = %t", got.session.ID, accepted, tc.accepted)
			}
			if _, accepted := backend.consumeTicket(id, "project", owner); accepted {
				t.Fatal("ticket could be replayed")
			}
		})
	}

	id := issue()
	ctrl.detach(sess.ID)
	if _, accepted := backend.consumeTicket(id, "project", owner); accepted {
		t.Fatal("ticket remained valid after detach")
	}
}
