package sandboxes

import (
	"context"
	"net/http"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// memberCreateFields are the create body's fields a member peer may send, and
// memberConfigFields its config's (ADR 26-12-09-609 §3, held to the floor ADR
// 26-12-02-549 §5 sets for a workload). They are listed, read off the body's
// own encoding, never found by refusing the fields known today: a field added
// to the create later reaches a member only once it is added here.
//
// Left out, so refused: the egress level, which merges into the box's policy
// as a union and so could reach hosts and passthrough an admin's levels left
// out. Listed but held to their zero value below: bindings, inline secret
// values and the discobox API, the fields that would give the box authority
// its creator does not hold. A member holds no secret; one reaches its box
// only through a binding an admin made, on the project or the harness
// configuration.
var (
	memberCreateFields = []string{"$schema", "harnessName", "config", "origin", "poolId", "discoboxApi", "bindings"}
	memberConfigFields = []string{
		"cpuVcpus", "memoryBytes", "harnessConfigId", "model", "modelReasoningLevel", "modelServiceTier",
		"description", "env", "git", "skills", "skillsSources", "features", "metaName", "name", "prompt",
		"secrets", "source", "sourceCodeReferences", "tags", "user",
	}
)

// refuseMemberAuthority refuses a member peer's create what memberCreateFields
// does not list, and the listed fields that would give the new discobox
// authority.
func refuseMemberAuthority(ctx context.Context, input services.CreateSandboxBody) error {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Role != model.PeerRoleMember {
		return nil
	}
	refuse := func(message string) error {
		return apperrors.NewStatusError(http.StatusForbidden, message)
	}
	if fields, err := onlyFields(&input, memberCreateFields...); err != nil {
		return err
	} else if !fields {
		return refuse("a member's create sets only the box's harness, pool, source and configuration; the rest is an admin's")
	}
	if config, ok := input.Config.Get(); ok {
		if fields, err := onlyFields(&config, memberConfigFields...); err != nil {
			return err
		} else if !fields {
			return refuse("a member's create does not set the box's egress, or any field an admin's create alone may set")
		}
		if len(config.Secrets) > 0 {
			return refuse("a member gives a new discobox no secret values; an admin binds secrets, on the project or the discobox")
		}
	}
	switch {
	case len(input.Bindings) > 0:
		return refuse("a member gives a new discobox no secret bindings; an admin binds secrets, on the project or the discobox")
	case input.DiscoboxApi.Or(false):
		return refuse("a member creates no discobox that may call the discobox API; an admin gives it")
	}
	return nil
}
