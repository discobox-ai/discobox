package secrets_test

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// answerHook runs onAnswer inside the transaction that answers a request,
// after the request's row is written and before the commit.
type answerHook struct {
	sentinelMarks
	onAnswer func()
}

func (h *answerHook) MarkRequestAnsweredTx(context.Context, *store.Store, *gorm.DB, string, string) error {
	h.onAnswer()
	return nil
}

// A denial of a secret request locks the sandbox before it writes the request,
// as an archive and a delete do when they close the sandbox's open requests.
// Writing the request first deadlocked with them on PostgreSQL (40P01): the
// event record locks the sandbox when the denial commits.
func TestASecretRequestDenialDoesNotDeadlockWithClosingTheSandboxsRequests(t *testing.T) {
	for name, closeRequests := range map[string]func(context.Context, *store.Store) error{
		"archive": func(ctx context.Context, st *store.Store) error {
			return st.Transaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
				return txStore.DenySandboxOpenRequestsTx(tx, "project-1", testSandboxID)
			})
		},
		"delete": func(ctx context.Context, st *store.Store) error {
			return st.DeleteSandbox(ctx, "project-1", testSandboxID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(testPrincipalContext(), 30*time.Second)
			defer cancel()
			svc, st, admin := postgresSchemaService(t, "denial")
			req := createAgentRequest(ctx, t, svc)
			closed := make(chan error, 1)
			svc.SetSecretHolders(&answerHook{onAnswer: func() {
				go func() { closed <- closeRequests(ctx, st) }()
				if !waitForLockWaiter(t, admin, "") {
					t.Errorf("the %s did not wait for the denial", name)
				}
			}})
			if err := svc.DenySecretRequest(ctx, "project-1", req.ID, ""); err != nil {
				t.Errorf("deny: %v", err)
			}
			if err := <-closed; err != nil {
				t.Errorf("%s: %v", name, err)
			}
			answered, err := st.GetSecretRequest(ctx, "project-1", req.ID)
			if err != nil {
				t.Fatal(err)
			}
			if answered.Status != model.SecretRequestStatusDenied || answered.DecidedBy == model.SecretBindingActorSystem {
				t.Errorf("request is %s by %q, want the person's denial", answered.Status, answered.DecidedBy)
			}
		})
	}
}
