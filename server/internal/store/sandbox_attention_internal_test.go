package store

import (
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// A kind the approval inbox lists and the projection does not read would
// never reach the event stream (ADR 26-12-02-358 Consequences). The kinds
// are model.ApprovalKinds, which the model checks against the inbox's.
func TestEveryApprovalKindIsProjected(t *testing.T) {
	var projected []string
	for _, source := range approvalSources {
		projected = append(projected, source.kind)
	}
	kinds := slices.Clone(model.ApprovalKinds)
	slices.Sort(projected)
	slices.Sort(kinds)
	if !slices.Equal(projected, kinds) {
		t.Fatalf("projected kinds %v, model.ApprovalKinds %v", projected, kinds)
	}
}
