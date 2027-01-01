package model

// This test guards against enum drift between the server's Go code and the
// canonical API contract in api/openapi/server.yaml. Go has no first-class
// enumerable enum type, but every enum-valued model field carries a
// machine-readable `enum:"..."` struct tag; this test cross-checks those tags
// against the enums declared in server.yaml, in both directions.
//
// Every enum in server.yaml must be classified exactly one way:
//   - name-matched: a model struct with the same name declares the same json
//     property with an identical `enum:` tag;
//   - aliased: an API-only schema (create/update bodies, event views) that
//     mirrors a model enum, mapped in yamlEnumAliases;
//   - yaml-owned: no Go model counterpart, listed with a reason in
//     yamlOwnedEnums.
//
// Adding an enum value to only one side, or adding a new enum without
// classifying it, fails this test with instructions.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	rootopenapi "github.com/discobox-ai/discobox/api/openapi"
	"gopkg.in/yaml.v3"
)

// yamlEnumAliases maps API-only schema properties to the model field that owns
// the value set. Both sides must stay identical.
var yamlEnumAliases = map[string]string{
	"CreateOIDCIssuerBody.kind": "OIDCIssuer.kind",
	"SetProjectMemberBody.role": "ProjectMember.role",
	// A pool reports a power operation's outcome with the vocabulary the
	// sandbox event reports it with (ADR 26-12-12-853 §5).
	"PoolPowerOperation.outcome": "SandboxEventPowerOperation.outcome",
	// The pool's sandbox OS is a manifest field, embedded in Pool and named
	// by the create body.
	"Pool.sandboxOs":                     "PoolManifest.sandboxOs",
	"CreatePoolBody.sandboxOs":           "PoolManifest.sandboxOs",
	"CreateSecretBody.type":              "Secret.type",
	"CreateSandboxSecretBindingBody.raw": "SecretBinding.raw",
	"CreateSecretBindingBody.raw":        "SecretBinding.raw",
	"SandboxBindingInput.raw":            "SecretBinding.raw",
	"SandboxCredential.raw":              "SecretBinding.raw",
	// A standing rejection as the sandbox holding the credential is told it.
	"SandboxCredentialRejection.reason":            "SecretRejection.reason",
	"SecretRequestPartDecision.raw":                "SecretBinding.raw",
	"SecretRequestPartDecision.as":                 "SecretRequestPart.approvedAs",
	"SandboxCredentialRequestPartStatus.grantedAs": "SecretRequestPart.approvedAs",
	"SandboxCredentialRequestPartStatus.raw":       "SecretBinding.raw",
	"CreateSecretBindingBody.targetKind":           "SecretBinding.targetKind",
	"BoundSecret.from":                             "SecretBinding.targetKind",
	"ResolveSandboxSecretResponse.status":          "SecretRequest.status",
	// The sandbox owns the full existence vocabulary, so the tag on the embedded
	// ResourceLifecycle is authoritative for it. The pool does not match:
	// only a sandbox can be archived (ADR 0022 §1), so Pool.desiredState is a
	// narrowing and moved to yamlOwnedEnums below.
	"SandboxRuntime.desiredState": "ResourceLifecycle.desiredState",
	// The runtime axis is declared on Sandbox rather than on the embedded
	// ResourceLifecycle, because only a sandbox has one (ADR 0034). The API
	// carries it inside the runtime object, so the two names differ.
	"SandboxRuntime.runtimeState": "Sandbox.runtimeState",
	// The failure reason sits on the embedded ResourceLifecycle beside the
	// message it classifies, and the API carries it inside the runtime object.
	"SandboxRuntime.errorReason": "ResourceLifecycle.errorReason",
	// A sandbox event's data is a projection of the sandbox (ADR 26-10-29-316
	// §1), so its axes are the sandbox's.
	"SandboxEventData.desiredState": "ResourceLifecycle.desiredState",
	"SandboxEventData.runtimeState": "Sandbox.runtimeState",
}

// yamlOwnedEnums lists contract enums with no authoritative Go model tag, with
// the reason. The contract in server.yaml is the single source of truth for
// these; server code must follow it.
//
//nolint:gosec // G101: these are contract enum names, not credentials.
var yamlOwnedEnums = map[string]string{
	"WhoAmI.kind":                            "which authenticator admitted the caller; no model stores it",
	"HarnessSignInState.state":               "derived from the declared credential needs and what is bound, on every read; no model stores it",
	"HarnessSignInFlow.kind":                 "Owned by the harness package (SignInPKCEPaste, SignInDeviceCode, SignInCodexDeviceCode), which validates a bundle's declaration; the model stores the providers whole.",
	"HarnessSignIn.encoding":                 "Owned by the harness package (SignInEncodingJSON, SignInEncodingForm), which validates a bundle's declaration; the model stores the providers whole.",
	"HarnessSignInClaim.source":              "Owned by the harness package (ClaimFromTokenResponse, ClaimFromJWT, ClaimFromURL), which validates a bundle's declaration; the model stores the providers whole.",
	"SandboxSkillMutation.operation":         "A request operation classified by the managed skills transition code.",
	"ProviderCheck.outcome":                  "A check's answer is never stored (ADR 26-11-15-089 §2), so no model holds it; the providers service reads it from the provider's error.",
	"PoolProxy.mode":                         "Owned by pkg/pooloutbound and validated at the API/configuration boundary; the model stores sealed intent.",
	"SecretRequestPartDecision.scope":        "approval input excludes legacy-unknown, which only describes older stored decisions",
	"SecretRouteGraphQL.operations[]":        "the GraphQL operation types a route names, owned by pkg/secretroute, whose Normalize refuses any other; model.SecretRoute is that package's Route",
	"SecretRouteGit.operations[]":            "the Git operations a route names, owned by pkg/secretroute, whose Normalize refuses any other; model.SecretRoute is that package's Route",
	"UpdateSecretBindingBody.raw":            "a binding's raw delivery plus none, which makes it a sentinel again (ADR 26-10-27-840)",
	"ResolveSandboxRawSecretResponse.status": "a narrowing of the resolve status: a raw value is never pending, only handed over or refused",
	"Pool.health":                            "derived by Pool.Health from heartbeat freshness and reported readiness",
	"RefreshSecretBody.via":                  "a narrowing of SecretRefreshAnswer.via: a client says it ran the command or a person entered the value; update is recorded only for an ordinary write",
	"Job.status":                             "job status is derived from the reconcile dirty set (jobs.jobFromMark); model.Job.Status is untagged text",
	"SourceRefresh.status":                   "a refresh's outcome, owned by pkg/sourcecache (Refreshed, NeedsCredential, Unreachable, MissingBranch, BindingConflict) and answered by the pool; never stored, so no model holds it",
	// Both axes now diverge per resource, which is what a single embedded tag
	// cannot express: the shared tag is the union, and each resource's schema
	// narrows it (ADR 0017 §2, ADR 0022 §1).
	"Pool.desiredState":                         "per-resource narrowing: a pool cannot be archived, so it omits the sandbox-only value in the shared tag",
	"Pool.state":                                "per-resource narrowing of the embedded ResourceLifecycle, whose shared tag is the union of both vocabularies",
	"SandboxRuntime.state":                      "per-resource narrowing of the embedded ResourceLifecycle",
	"SandboxEventData.state":                    "per-resource narrowing of the embedded ResourceLifecycle, as SandboxRuntime.state is",
	"SandboxEventProgram.state":                 "OSC 7501's vocabulary, owned by the root programstatus package; the store projects it from AgentStatus, which it stores as opaque JSON",
	"SandboxEventProgram.kind":                  "OSC 7501's vocabulary, owned by the root programstatus package; the store projects it from AgentStatus, which it stores as opaque JSON",
	"SandboxRuntime.displayState":               "derived presentation state computed by Sandbox.DisplayState, not stored on the model",
	"SandboxEventData.displayState":             "the same derived presentation state (Sandbox.DisplayState), projected into each sandbox event rather than stored on the model",
	"PoolSandboxState.state":                    "the pool agent's reporting vocabulary: the states a runtime can actually observe, a subset of the model's",
	"PoolSandboxStartedFrom.from":               "what a pool made a box from, reported on the state channel; the model stores it as opaque JSON in SandboxStartedFrom's shape, and TestStartedFromVocabulariesMatch pins the two schemas together",
	"SandboxStartedFrom.from":                   "what a pool made a box from, stored as opaque JSON as the pool reported it (model.Sandbox.StartedFrom)",
	"SandboxTool.runs":                          "a declaration's vocabulary, owned by the root tools package and listed by the sandbox agent; no model stores it (ADR 0125)",
	"SandboxTool.layer":                         "the sandbox's two declaration directories, owned by the root tools package; no model stores it (ADR 0125)",
	"SandboxExec.status":                        "exec lifecycle is owned by the sandbox-agent",
	"WatchedExec.status":                        "SandboxExec.status as the sandbox's watch sends it; the sandbox agent's watch test pins WatchedExec to SandboxExec",
	"SandboxService.status":                     "service state is derived by the sandbox-agent from the exec running a repository-declared service (ADR 0070); the server stores nothing about services",
	"SandboxServicePort.protocol":               "a declaration's stated protocol, read by the sandbox-agent from the service's front matter (ADR 26-11-24-806); the server stores nothing about services",
	"SandboxAgentProgramStatus.state":           "OSC 7501's vocabulary, owned by the root programstatus package and reported by the sandbox-agent (ADR 26-10-16-424); the server stores AgentStatus as opaque JSON",
	"SandboxAgentProgramStatus.kind":            "OSC 7501's vocabulary, owned by the root programstatus package and reported by the sandbox-agent (ADR 26-10-16-424); the server stores AgentStatus as opaque JSON",
	"SandboxExecWaitProgramState.state":         "OSC 7501's vocabulary, owned by the root programstatus package; a terminal wait the sandbox-agent serves and the server only proxies (ADR 26-11-04-204 §5)",
	"SandboxExecWaitProgramState.kind":          "OSC 7501's vocabulary, owned by the root programstatus package; a terminal wait the sandbox-agent serves and the server only proxies (ADR 26-11-04-204 §5)",
	"SandboxAgentProvisionStatus.state":         "provision.json's vocabulary, owned by the root provisionspec package and reported by the sandbox-agent (ADR 26-10-16-423 §6); the server stores AgentStatus as opaque JSON",
	"SandboxAgentProvisionFeature.state":        "provision.json's vocabulary, owned by the root provisionspec package and reported by the sandbox-agent (ADR 26-10-16-423 §6); the server stores AgentStatus as opaque JSON",
	"SandboxAgentProvisionFeature.how":          "provision.json's vocabulary, owned by the root provisionspec package and reported by the sandbox-agent (ADR 26-10-16-423 §6); the server stores AgentStatus as opaque JSON",
	"SandboxAgentUninitializedSubmodule.reason": "why a submodule is not checked out, reported by the sandbox-agent, which the server only proxies",
	"SandboxAgentOOMKill.limit":                 "which memory limit killed a process, reported by the sandbox-agent; the server stores AgentStatus as opaque JSON",
	"SandboxAgentListeningPort.protocol":        "what a port speaks, reported by the sandbox-agent, which the server only proxies (ADR 26-12-31-025 §6)",
	"SandboxAgentSourceState.state":             "a source's delivery state, reported by the sandbox-agent; the server stores AgentStatus as opaque JSON",
	"SandboxAgentSourceState.waitingOn":         "what a source's delivery waits on, reported by the sandbox-agent; the server stores AgentStatus as opaque JSON",
	"SandboxAgentResourceUsage.source":          "where a resource reading came from, reported by the sandbox-agent, which the server only proxies",
	"SandboxExecLogEntry.stream":                "exec log streams are owned by the sandbox-agent",
	"SandboxExecWaitResult.reason":              "what ended a terminal wait, reported by the sandbox-agent (ADR 0137); nothing on a model stores it",
	"HarnessVolume.volume":                      "value set is owned by harness.VolumeKind in the root module, not a server/internal/model enum tag",
	"HarnessVolume.scope":                       "value set is owned by harness.VolumeScope in the root module, not a server/internal/model enum tag (ADR 0094 §3)",
	"SandboxUpgrade.reason":                     "derived at read time by services.SandboxUpgrade from the pin and the harness config; nothing on the model stores it",
	// A widening rather than a narrowing, which is why it is not an alias of
	// Project.sandboxUpgradePolicy: the write body also accepts "" to restore
	// the server default, the same affordance archiveRetentionSeconds gets from
	// zero (ADR 0082 §3). A project is never served "" -- the field is omitted.
	"UpdateProjectBody.sandboxUpgradePolicy": "input-only widening of Project.sandboxUpgradePolicy: the empty value restores the server default and is never served",
	"CreateProjectBody.copy[]":               "names the resource kinds a project copy takes; a request-shaping vocabulary with no persisted field behind it",
	// Deliberately not SecretRequest.status. The protocol answers "may I use
	// this?", which is not the same question as "was this request approved?": a
	// grant revoked after approval leaves the request approved and the answer
	// no. services.AgentCredentialRequestStatus is the one place that maps
	// between them (ADR 0031).
	"SandboxCredentialRequestStatus.status":     "the agent credentials protocol's vocabulary, owned by agentcreds in the root module and mapped from the request status plus grant liveness",
	"SandboxCredentialRequestPartStatus.status": "the agent credentials protocol's vocabulary for one part of a request, mapped from the part's outcome plus its binding's liveness (ADR 26-11-02-022 §4)",
	"SecretRequestPartDecision.decision":        "an answer's decision on one part of a request; what is stored is SecretRequestPart.outcome (ADR 26-11-02-022 §4)",
	"SandboxCredential.purpose":                 "what a binding lets a sandbox do with a credential, read off SecretBinding's use and delegate flags; no model stores it as a word",
	"SandboxTrustRequestStatus.status":          "the agent credentials protocol's vocabulary, owned by agentcreds in the root module and mapped from the request status plus trust liveness (ADR 0149)",
	"ApprovalRequest.kind":                      "which resource an inbox item is, set by the approval-requests read model; no model stores it (ADR 0149 §7)",
	// The proxy's observation vocabulary, not the control plane's judgment.
	// What is stored is SecretRejection.reason, which these three outcomes are
	// an input to rather than a spelling of: `accepted` stores nothing at all,
	// and both rejections can land on any of the reasons depending on what a
	// renewal does (ADR 0132 §3).
	"ReportSandboxSecretRejectionBody.outcome": "what a pool agent's proxy observed, owned by the proxy package in the root module; the control plane's own vocabulary is SecretRejection.reason",
}

func TestModelEnumTagsMatchOpenAPI(t *testing.T) {
	modelEnums := parseModelEnumTags(t)
	yamlEnums := parseServerYAMLEnums(t)

	// Every alias must point from a live yaml enum to a live model enum, and
	// every yaml-owned entry must still exist, so the lists never go stale.
	for yamlKey, modelKey := range yamlEnumAliases {
		if _, ok := yamlEnums[yamlKey]; !ok {
			t.Errorf("yamlEnumAliases entry %q no longer exists in server.yaml; remove it", yamlKey)
		}
		if _, ok := modelEnums[modelKey]; !ok {
			t.Errorf("yamlEnumAliases target %q has no enum tag in the model package; fix the alias", modelKey)
		}
	}
	for yamlKey := range yamlOwnedEnums {
		if _, ok := yamlEnums[yamlKey]; !ok {
			t.Errorf("yamlOwnedEnums entry %q no longer exists in server.yaml; remove it", yamlKey)
		}
		if _, aliased := yamlEnumAliases[yamlKey]; aliased {
			t.Errorf("%q is both aliased and yaml-owned; pick one", yamlKey)
		}
	}

	// Every enum in server.yaml must be classified and, when it has a model
	// counterpart, identical to it.
	for yamlKey, yamlValues := range yamlEnums {
		modelKey := yamlKey
		if alias, ok := yamlEnumAliases[yamlKey]; ok {
			modelKey = alias
		}
		if modelValues, ok := modelEnums[modelKey]; ok {
			if !sameValueSet(yamlValues, modelValues) {
				t.Errorf("enum drift for %s: server.yaml has %v, model tag on %s has %v\n"+
					"update the `enum:\"...\"` tag and api/openapi/server.yaml together, then run `go tool task generate`",
					yamlKey, yamlValues, modelKey, modelValues)
			}
			continue
		}
		if _, ok := yamlOwnedEnums[yamlKey]; ok {
			continue
		}
		t.Errorf("unclassified enum %s in server.yaml: add a matching `enum:\"...\"` tag to the model field, "+
			"map it in yamlEnumAliases, or record it in yamlOwnedEnums with a reason", yamlKey)
	}

	// Reverse direction: a model enum tag whose schema and property exist in
	// server.yaml must be declared as an enum there too. A property that lost
	// its enum (or never gained one) is contract drift.
	yamlProps := parseServerYAMLProperties(t)
	for modelKey, modelValues := range modelEnums {
		if _, hasEnum := yamlEnums[modelKey]; hasEnum {
			continue
		}
		if yamlProps[modelKey] {
			t.Errorf("model field %s declares enum %v but server.yaml's matching property has no enum; "+
				"add it to api/openapi/server.yaml and run `go tool task generate`", modelKey, modelValues)
		}
	}
}

// parseModelEnumTags walks this package's source and returns
// "StructName.jsonFieldName" -> enum values for every field with an
// `enum:"..."` struct tag. Parsing source (rather than using reflection over a
// hand-kept type list) means new structs and fields are picked up
// automatically.
func parseModelEnumTags(t *testing.T) map[string][]string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read model package dir: %v", err)
	}
	fset := token.NewFileSet()
	enums := map[string][]string{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			structType, ok := spec.Type.(*ast.StructType)
			if !ok {
				return true
			}
			for _, field := range structType.Fields.List {
				if field.Tag == nil {
					continue
				}
				tag := reflect.StructTag(strings.Trim(field.Tag.Value, "`"))
				enumTag, ok := tag.Lookup("enum")
				if !ok || enumTag == "" {
					continue
				}
				jsonName, _, _ := strings.Cut(tag.Get("json"), ",")
				if jsonName == "" || jsonName == "-" {
					continue
				}
				enums[spec.Name.Name+"."+jsonName] = strings.Split(enumTag, ",")
			}
			return true
		})
	}
	if len(enums) == 0 {
		t.Fatal("no enum tags found in the model package; the parser is broken")
	}
	return enums
}

type yamlSchemaDoc struct {
	Components struct {
		Schemas map[string]struct {
			Properties map[string]struct {
				Enum  []string `yaml:"enum"`
				Items *struct {
					Enum []string `yaml:"enum"`
				} `yaml:"items"`
			} `yaml:"properties"`
		} `yaml:"schemas"`
	} `yaml:"components"`
}

func parseServerYAMLDoc(t *testing.T) yamlSchemaDoc {
	t.Helper()
	var doc yamlSchemaDoc
	if err := yaml.Unmarshal(rootopenapi.ServerYAML, &doc); err != nil {
		t.Fatalf("parse server.yaml: %v", err)
	}
	if len(doc.Components.Schemas) == 0 {
		t.Fatal("no schemas found in server.yaml; the parser is broken")
	}
	return doc
}

// parseServerYAMLEnums returns "SchemaName.propertyName" -> enum values for
// every property (or array item, keyed "SchemaName.propertyName[]") declaring
// an enum in the canonical contract.
func parseServerYAMLEnums(t *testing.T) map[string][]string {
	t.Helper()
	doc := parseServerYAMLDoc(t)
	enums := map[string][]string{}
	for name, schema := range doc.Components.Schemas {
		for prop, spec := range schema.Properties {
			if len(spec.Enum) > 0 {
				enums[name+"."+prop] = spec.Enum
			}
			if spec.Items != nil && len(spec.Items.Enum) > 0 {
				enums[name+"."+prop+"[]"] = spec.Items.Enum
			}
		}
	}
	return enums
}

// parseServerYAMLProperties returns the set of "SchemaName.propertyName" keys
// present in the contract, enum or not, for the reverse drift check.
func parseServerYAMLProperties(t *testing.T) map[string]bool {
	t.Helper()
	doc := parseServerYAMLDoc(t)
	props := map[string]bool{}
	for name, schema := range doc.Components.Schemas {
		for prop := range schema.Properties {
			props[name+"."+prop] = true
		}
	}
	return props
}

func sameValueSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	as, bs := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(as)
	sort.Strings(bs)
	return fmt.Sprint(as) == fmt.Sprint(bs)
}
