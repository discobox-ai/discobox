package harnessconfigs

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A create, of a root or of a variant, with a name or a slug another harness
// config in the project holds is refused as a conflict naming it.
func TestCreateHarnessConfigTakenNameOrSlugConflicts(t *testing.T) {
	ctx := context.Background()
	svc, _ := bundleService(t)
	root := variantRoot(t, svc)
	bundle, extends := apigen.NewOptString(root.Bundle), apigen.NewOptString(root.ID)
	for name, tc := range map[string]struct {
		body services.CreateHarnessConfigBody
		want string
	}{
		"root name":    {services.CreateHarnessConfigBody{Bundle: bundle, Slug: apigen.NewOptString("other"), Name: apigen.NewOptString(root.Name)}, `harness config name "Acme" already in use`},
		"root slug":    {services.CreateHarnessConfigBody{Bundle: bundle, Slug: apigen.NewOptString(root.Slug), Name: apigen.NewOptString("Other")}, `harness config slug "acme" already in use`},
		"variant name": {services.CreateHarnessConfigBody{Extends: extends, Slug: apigen.NewOptString("other"), Name: apigen.NewOptString(root.Name)}, `harness config name "Acme" already in use`},
		"variant slug": {services.CreateHarnessConfigBody{Extends: extends, Slug: apigen.NewOptString(root.Slug), Name: apigen.NewOptString("Other")}, `harness config slug "acme" already in use`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := svc.CreateHarnessConfig(ctx, "project-1", tc.body)
			var status apperrors.StatusError
			if !errors.As(err, &status) || status.Status != http.StatusConflict || err.Error() != tc.want {
				t.Fatalf("err = %v, want a 409 %q", err, tc.want)
			}
		})
	}
}

// A new built-in whose name a person's harness config holds fails its seed with
// an error naming both the built-in and the name, so the operator knows which
// config to rename.
func TestSeedBuiltInWithATakenNameNamesIt(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.CreateHarnessConfig(ctx, &model.HarnessConfig{ProjectID: "project-1", Slug: "mine", Name: "Claude Code"}); err != nil {
		t.Fatal(err)
	}
	const bundle = "discobox-harness-claude-code:v1"
	svc := &Service{
		store:     st,
		inspector: &stubInspector{byImage: map[string]imageMetadata{bundle: {BundleDigest: "sha256:new"}}},
		harnesses: bundleReferences(map[string]string{"claude-code": bundle}),
	}
	err := svc.SeedBuiltIns(ctx, "project-1")
	if !errors.Is(err, store.ErrHarnessConfigNameTaken) || !strings.Contains(err.Error(), `built-in harness claude-code named "Claude Code"`) {
		t.Fatalf("seed err = %v, want ErrHarnessConfigNameTaken naming the built-in and its name", err)
	}
}
