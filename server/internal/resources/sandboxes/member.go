package sandboxes

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// memberCreate is the shape of the create body a member peer may send (ADR
// 26-12-09-609 §3, held to the floor ADR 26-12-02-549 §5 sets for a
// workload): every field it may set, at every depth, read off the body's own
// encoding. Fields are listed, never found by refusing the ones known today,
// so a field added to the create later, or to a type it nests, reaches a
// member only once it is added here; TestMemberCreateShapeClassifiesEveryField
// fails until it is classified.
//
// Left out, so refused: the egress level, which merges into the box's policy
// as a union and so could reach hosts and passthrough an admin's levels left
// out; and followed skills, which have the box take later publications from a
// source. Listed but held to their zero value below: bindings, inline secret
// values and the discobox API, the fields that would give the box authority
// its creator does not hold. A member holds no secret; one reaches its box
// only through a binding an admin made, on the project or the harness
// configuration.
var memberCreate = memberShape{
	"$schema": nil, "harnessName": nil, "poolId": nil, "discoboxApi": nil, "bindings": nil,
	"origin": memberShape{"hostId": nil, "hostname": nil, "user": nil},
	"config": memberShape{
		"cpuVcpus": nil, "memoryBytes": nil, "harnessConfigId": nil, "model": nil, "modelReasoningLevel": nil,
		"modelServiceTier": nil, "description": nil, "metaName": nil, "name": nil, "prompt": nil,
		"env": nil, "tags": nil, "secrets": nil,
		"git":                  memberShape{"userEmail": nil, "userName": nil},
		"skills":               memberMapOf{memberShape{"skill": nil, "files": memberShape{"path": nil, "content": nil, "executable": nil}}},
		"skillsSources":        memberShape{"directory": nil, "source": nil},
		"features":             memberMapOf{memberShape{"enabled": nil}},
		"source":               memberGitSource,
		"sourceCodeReferences": memberMapOf{memberGitSource},
		"user": memberShape{
			"additionalGroups": nil, "gid": nil, "groupName": nil, "homeDirectory": nil, "name": nil, "uid": nil,
		},
	},
}

var memberGitSource = memberShape{
	"checkout": memberShape{"commit": nil, "refName": nil, "refType": nil},
	"cacheKey": nil, "defaultBranch": nil, "delivery": nil, "kind": nil, "localDirectory": nil,
	"noLocalCommits": nil, "noLocalGitDirectory": nil, "noLocalRepository": nil, "purpose": nil,
	"slug": nil, "upstreamUrl": nil, "url": nil,
	"destination": memberShape{"directory": nil, "workingDirectory": nil},
	"workspace":   memberShape{"baseCommit": nil, "mode": nil, "snapshotRef": nil},
}

// memberShape is an object's fields a member may set, each with the shape of
// its value: nil for a value with no fields of its own (a scalar, a list of
// them, or a map from free names to them), a memberShape for an object, a
// memberMapOf for a map from free names to objects. A list takes its
// elements' shape.
type memberShape map[string]any

type memberMapOf struct{ value memberShape }

// memberAllows reports whether the encoded value sets only what shape lists.
func memberAllows(shape any, raw json.RawMessage) (bool, error) {
	if shape == nil {
		return true, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true, nil
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return false, err
		}
		for _, item := range items {
			if ok, err := memberAllows(shape, item); err != nil || !ok {
				return ok, err
			}
		}
		return true, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return false, err
	}
	for name, value := range fields {
		var inner any
		switch s := shape.(type) {
		case memberShape:
			listed, ok := s[name]
			if !ok {
				return false, nil
			}
			inner = listed
		case memberMapOf:
			inner = s.value
		}
		if ok, err := memberAllows(inner, value); err != nil || !ok {
			return ok, err
		}
	}
	return true, nil
}

// refuseMemberAuthority refuses a member peer's create what memberCreate does
// not list, at any depth, and then the listed fields that would give the new
// discobox authority.
func refuseMemberAuthority(ctx context.Context, input services.CreateSandboxBody) error {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Role != model.PeerRoleMember {
		return nil
	}
	refuse := func(message string) error {
		return apperrors.NewStatusError(http.StatusForbidden, message)
	}
	encoded, err := input.MarshalJSON()
	if err != nil {
		return err
	}
	if allowed, err := memberAllows(memberCreate, encoded); err != nil {
		return err
	} else if !allowed {
		return refuse("a member's create does not set the box's egress, or any field an admin's create alone may set")
	}
	if config, ok := input.Config.Get(); ok {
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
