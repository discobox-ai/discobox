package lockrace_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"gorm.io/gorm"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
	"github.com/discobox-ai/discobox/server/internal/resources/secrets"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/internal/store/lockrace"
)

// fixture is the sandboxes and the secrets services on one database, wired to
// each other as the server wires them. box runs on pool-1 with the harness
// config codex, which owns the secret login.
type fixture struct {
	t         *testing.T
	store     *store.Store
	sandboxes *sandboxes.Service
	secrets   *secrets.Service
	codex     *model.HarnessConfig
	login     *model.Secret
}

const box = "box"

// idleProvider is a provider whose pools nothing is asked of.
type idleProvider struct{ sandbox.Provider }

func (idleProvider) Definition() sandbox.ProviderDefinition { return sandbox.ProviderDefinition{} }

// release is the bundles of a server's release.
type release struct{}

func (release) LatestRelease() services.ReleasePins {
	return services.ReleasePins{
		Platform: model.BundlePin{Reference: "ghcr.io/discobox-ai/discobox-platform:v1", Digest: "sha256:" + digest},
		Agent:    model.BundlePin{Reference: "ghcr.io/discobox-ai/discobox-agent:v1", Digest: "sha256:" + digest},
	}
}

func (r release) CurrentRelease(context.Context) (services.ReleasePins, error) {
	return r.LatestRelease(), nil
}

func newFixture(t *testing.T, dsn string) *fixture {
	t.Helper()
	ctx := context.Background()
	st, db := lockrace.Open(t, dsn)
	engine, err := reconcile.New(db.Write, reconcile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	member, err := cluster.Join(ctx, db.Write, cluster.Options{SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(member.Leave)
	manager := sandbox.NewProviderManager(st)
	manager.RegisterProvider("docker", idleProvider{})
	f := &fixture{t: t, store: st,
		sandboxes: sandboxes.NewService(st, manager, "user-1", engine),
		secrets:   secrets.NewService(st, member, sandbox.EndpointPolicy{}),
	}
	f.secrets.SetSecretHolders(f.sandboxes)
	f.sandboxes.SetSecrets(f.secrets)
	f.sandboxes.SetReleaseBundles(release{})
	// A create waits for the pool's first report.
	if _, _, err := st.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
	f.codex = &model.HarnessConfig{ProjectID: "project-1", Slug: "codex", Name: "Codex", RunCommand: []string{"codex"},
		Bundle: "ghcr.io/discobox-ai/discobox-harness-codex:v1", BundleDigest: "sha256:" + digest,
		Secrets: []model.HarnessConfigSecret{{Name: "OPENAI_API_KEY", Required: true}},
		Providers: []harness.Provider{{
			ID: "openai", EnvName: "OPENAI_API_KEY", Types: []string{harness.CredentialToken},
			Routes: []harness.Route{{Hosts: []string{"api.openai.com"}}},
		}},
	}
	if err := st.CreateHarnessConfig(ctx, f.codex); err != nil {
		t.Fatal(err)
	}
	f.login = f.secret("login", "api.openai.com")
	f.bind(&model.SecretBinding{SecretID: f.login.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: f.codex.ID, EnvName: "OPENAI_API_KEY"})
	f.sandbox(box)
	return f
}

// person is the context of the project's owner.
func person(ctx context.Context) context.Context {
	return auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1"})
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) sandbox(id string) {
	f.t.Helper()
	sandbox := &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id, HarnessConfigID: &f.codex.ID}
	sandbox.DesiredState, sandbox.State = model.DesiredStatePresent, model.SandboxStateReady
	f.must(f.store.CreateSandbox(context.Background(), sandbox))
}

func (f *fixture) secret(name, host string) *model.Secret {
	f.t.Helper()
	secret, err := f.secrets.CreateSecret(person(context.Background()), "project-1", services.CreateSecretBody{
		Name: name, Type: serverapi.CreateSecretBodyTypeToken,
		Value:  serverapi.SecretValue{Token: serverapi.NewOptString("token-" + name + "-realrealrealreal")},
		Routes: serverapi.NewOptNilSecretRouteInputArray([]serverapi.SecretRouteInput{{Hosts: []string{host}}}),
	})
	f.must(err)
	return secret
}

// bind stores a use binding as a person made it.
func (f *fixture) bind(binding *model.SecretBinding) {
	f.t.Helper()
	binding.ProjectID, binding.Use = "project-1", true
	f.must(f.store.CreateSecretBinding(context.Background(), binding, store.BindingChange{Actor: "user-1"}))
}

// ask files box's request for a credential in env.
func (f *fixture) ask(env string) *model.SecretRequest {
	f.t.Helper()
	request, err := f.secrets.CreateSandboxCredentialRequest(context.Background(), "pool-1", services.CreateSandboxCredentialRequestBody{
		SandboxId: box, Name: env, EnvVar: serverapi.NewOptString(env), Hosts: []string{"api.github.com"},
	})
	f.must(err)
	return request
}

// refuse records that an upstream refused the login on box.
func (f *fixture) refuse() {
	f.t.Helper()
	f.must(f.store.RecordSecretRejection(context.Background(), f.refusal()))
}

func (f *fixture) refusal() *model.SecretRejection {
	return &model.SecretRejection{ProjectID: "project-1", SecretID: f.login.ID, Host: "api.openai.com", Reason: model.SecretRejectionReasonUnrefreshable, SandboxID: box}
}

// answered is an error that says the other side came first: what the operation
// was asked to act on is gone, or has been answered.
func answered(err error) bool {
	var status apperrors.StatusError
	if errors.As(err, &status) {
		return status.Status >= http.StatusBadRequest && status.Status < http.StatusInternalServerError
	}
	return errors.Is(err, store.ErrNotFound)
}

func (f *fixture) archive() lockrace.Operation {
	return lockrace.Operation{Name: "archive", Do: func(ctx context.Context) error {
		_, err := f.sandboxes.DeleteSandbox(ctx, "project-1", box)
		return err
	}}
}

func (f *fixture) deleteRow() lockrace.Operation {
	return lockrace.Operation{Name: "delete", MayFail: answered, Do: func(ctx context.Context) error {
		return f.store.DeleteSandbox(ctx, "project-1", box)
	}}
}

func (f *fixture) approve(request *model.SecretRequest, secret *model.Secret) lockrace.Operation {
	return lockrace.Operation{Name: "approval", MayFail: answered, Do: func(ctx context.Context) error {
		_, err := f.secrets.ApproveSecretRequest(person(ctx), "project-1", request.ID, services.ApproveSecretRequestBody{
			SecretId: serverapi.NewOptString(secret.ID),
			Use:      serverapi.NewOptSecretRequestPartDecision(serverapi.SecretRequestPartDecision{Decision: serverapi.SecretRequestPartDecisionDecisionApprove}),
		})
		return err
	}}
}

func (f *fixture) deny(request *model.SecretRequest) lockrace.Operation {
	return lockrace.Operation{Name: "denial", MayFail: answered, Do: func(ctx context.Context) error {
		return f.secrets.DenySecretRequest(person(ctx), "project-1", request.ID, "")
	}}
}

func (f *fixture) newValue(secret *model.Secret) lockrace.Operation {
	return lockrace.Operation{Name: "new value", Do: func(ctx context.Context) error {
		_, err := f.secrets.UpdateSecret(person(ctx), "project-1", secret.ID, services.UpdateSecretBody{
			Value: serverapi.NewOptSecretValue(serverapi.SecretValue{Token: serverapi.NewOptString("token-new-realrealrealreal")}),
		})
		return err
	}}
}

func (f *fixture) deleteSecret(secret *model.Secret) lockrace.Operation {
	return lockrace.Operation{Name: "secret delete", MayFail: answered, Do: func(ctx context.Context) error {
		return f.secrets.DeleteSecret(person(ctx), "project-1", secret.ID)
	}}
}

// noOpenRequest checks that the requests of a box that is archived or gone are
// closed, and that one both sides could answer has the answer of one of them.
func (f *fixture) noOpenRequest(t *testing.T) {
	t.Helper()
	requests, err := f.store.ListSecretRequests(context.Background(), "project-1", model.SecretRequestStatusPending)
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) > 0 {
		t.Errorf("%d requests are still open: %+v", len(requests), requests)
	}
}

// A person answers a request while the discobox that filed it is archived or
// deleted.
func TestRaceAnAnswerToASecretRequest(t *testing.T) {
	for name, operations := range map[string]func(f *fixture, request *model.SecretRequest) (answer, other lockrace.Operation){
		"denial and archive": func(f *fixture, request *model.SecretRequest) (lockrace.Operation, lockrace.Operation) {
			return f.deny(request), f.archive()
		},
		"denial and delete": func(f *fixture, request *model.SecretRequest) (lockrace.Operation, lockrace.Operation) {
			return f.deny(request), f.deleteRow()
		},
		"approval and archive": func(f *fixture, request *model.SecretRequest) (lockrace.Operation, lockrace.Operation) {
			return f.approve(request, f.secret("github", "api.github.com")), f.archive()
		},
		"approval and delete": func(f *fixture, request *model.SecretRequest) (lockrace.Operation, lockrace.Operation) {
			return f.approve(request, f.secret("github", "api.github.com")), f.deleteRow()
		},
	} {
		t.Run(name, func(t *testing.T) {
			lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
				f := newFixture(t, dsn)
				answer, other := operations(f, f.ask("GITHUB_TOKEN"))
				return lockrace.Race{Store: f.store, A: answer, B: other, Check: f.noOpenRequest}
			})
		})
	}
}

// Two approvals for one discobox, with two secrets and with the same one.
func TestRaceTwoApprovals(t *testing.T) {
	for name, same := range map[string]bool{"one secret": true, "two secrets": false} {
		t.Run(name, func(t *testing.T) {
			lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
				f := newFixture(t, dsn)
				first := f.secret("github", "api.github.com")
				second := first
				if !same {
					second = f.secret("other", "api.github.com")
				}
				a, b := f.approve(f.ask("FIRST_TOKEN"), first), f.approve(f.ask("SECOND_TOKEN"), second)
				a.MayFail, b.MayFail = nil, nil
				return lockrace.Race{Store: f.store, A: a, B: b, Check: func(t *testing.T) {
					f.noOpenRequest(t)
					bindings, err := f.store.ListSecretBindings(context.Background(), "project-1", store.SecretBindingFilter{})
					if err != nil {
						t.Fatal(err)
					}
					got := map[string]bool{}
					for _, binding := range bindings {
						got[binding.EnvName] = true
					}
					// A discobox holds a secret in one variable, the one
					// approved last.
					if (same && !got["FIRST_TOKEN"] && !got["SECOND_TOKEN"]) || (!same && (!got["FIRST_TOKEN"] || !got["SECOND_TOKEN"])) {
						t.Errorf("the bindings are for %v, want what both approvals gave", got)
					}
				}}
			})
		})
	}
}

// A secret is replaced or deleted while a person approves a request with it.
func TestRaceAnApprovalAgainstAWriteOfItsSecret(t *testing.T) {
	for name, write := range map[string]func(f *fixture, secret *model.Secret) lockrace.Operation{
		"new value": (*fixture).newValue,
		"delete":    (*fixture).deleteSecret,
	} {
		t.Run(name, func(t *testing.T) {
			lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
				f := newFixture(t, dsn)
				secret := f.secret("github", "api.github.com")
				return lockrace.Race{Store: f.store, A: f.approve(f.ask("GITHUB_TOKEN"), secret), B: write(f, secret)}
			})
		})
	}
}

// A person answers a host trust request while the discobox that filed it is
// deleted.
func TestRaceAnAnswerToAHostTrustRequest(t *testing.T) {
	for name, answer := range map[string]func(ctx context.Context, f *fixture, request string) error{
		"approval": func(ctx context.Context, f *fixture, request string) error {
			_, err := f.secrets.ApproveTrustRequest(person(ctx), "project-1", request, services.ApproveTrustRequestBody{})
			return err
		},
		"denial": func(ctx context.Context, f *fixture, request string) error {
			return f.secrets.DenyTrustRequest(person(ctx), "project-1", request, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
				f := newFixture(t, dsn)
				request, err := f.secrets.CreateSandboxTrustRequest(context.Background(), "pool-1", services.CreateSandboxTrustRequestBody{
					SandboxId: box, Host: "34.70.64.109",
					ObservedChain: []serverapi.ObservedCertificate{{
						Subject: "CN=server", Issuer: "CN=server", NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
						SHA256: digest, SpkiSha256: digest, Pem: "pem", SelfSigned: serverapi.NewOptBool(true),
					}},
				})
				f.must(err)
				return lockrace.Race{Store: f.store, B: f.deleteRow(), A: lockrace.Operation{Name: name, MayFail: answered, Do: func(ctx context.Context) error {
					return answer(ctx, f, request.ID)
				}}}
			})
		})
	}
}

const digest = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

// A secret is deleted while one of its bindings is revoked, where the binding
// was handed on under a lower ID.
func TestRaceASecretDeleteAgainstARevocation(t *testing.T) {
	lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
		f := newFixture(t, dsn)
		f.sandbox("worker")
		secret := f.secret("github", "api.github.com")
		f.bind(&model.SecretBinding{ID: "bind-2", SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: box, EnvName: "GH_TOKEN"})
		f.bind(&model.SecretBinding{ID: "bind-1", SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: "worker", EnvName: "GH_TOKEN", ParentID: "bind-2"})
		return lockrace.Race{Store: f.store, A: f.deleteSecret(secret),
			B: lockrace.Operation{Name: "revocation", MayFail: answered, Do: func(ctx context.Context) error {
				_, err := f.secrets.DeleteSecretBinding(person(ctx), "project-1", "bind-2")
				return err
			}},
			Check: func(t *testing.T) {
				bindings, err := f.store.ListSecretBindings(context.Background(), "project-1", store.SecretBindingFilter{})
				if err != nil {
					t.Fatal(err)
				}
				for _, binding := range bindings {
					if binding.SecretID == secret.ID {
						t.Errorf("binding %s is left of the deleted secret", binding.ID)
					}
				}
			},
		}
	})
}

// A harness config's refused login gets a new value, or is refused, while a
// discobox on that harness config is created or unarchived. lockrace checks
// that the discobox's latest event then shows what stands.
func TestRaceARefusalAgainstASandboxThatJoins(t *testing.T) {
	type joining = func(f *fixture) lockrace.Operation
	joins := map[string]joining{
		"create": func(f *fixture) lockrace.Operation {
			return lockrace.Operation{Name: "create", Do: func(ctx context.Context) error {
				_, err := f.sandboxes.CreateSandbox(person(ctx), "project-1", services.CreateSandboxBody{
					HarnessName: serverapi.NewOptString("codex"), PoolId: serverapi.NewOptString("pool-1"),
				})
				return err
			}}
		},
		"unarchive": func(f *fixture) lockrace.Operation {
			f.must(f.archive().Do(context.Background()))
			return lockrace.Operation{Name: "unarchive", Do: func(ctx context.Context) error {
				return f.sandboxes.UnarchiveSandbox(person(ctx), "project-1", box)
			}}
		},
	}
	for name, join := range joins {
		t.Run("new value and "+name, func(t *testing.T) {
			lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
				f := newFixture(t, dsn)
				f.refuse()
				return lockrace.Race{Store: f.store, A: f.newValue(f.login), B: join(f), Check: func(t *testing.T) {
					events, err := f.store.ListLatestSandboxEvents(context.Background(), "project-1", 1<<62)
					if err != nil {
						t.Fatal(err)
					}
					for _, event := range events {
						var data model.SandboxEventData
						if err := json.Unmarshal(event.Data, &data); err != nil {
							t.Fatal(err)
						}
						if len(data.Rejections) > 0 {
							t.Errorf("the latest event of %s shows the refusal of the old value: %+v", event.SandboxID, data.Rejections)
						}
					}
				}}
			})
		})
		t.Run("refusal and "+name, func(t *testing.T) {
			lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
				f := newFixture(t, dsn)
				return lockrace.Race{Store: f.store, B: join(f), A: lockrace.Operation{Name: "refusal", Do: func(ctx context.Context) error {
					return f.store.RecordSecretRejection(ctx, f.refusal())
				}}}
			})
		})
	}
}

// Two sandboxes hit a refusal of one secret at one host at the same time. No
// harness config owns the secret, so only the last sandbox to hit it shows it,
// and the other one's latest event must not.
func TestRaceTwoRefusalsOfOneSecret(t *testing.T) {
	for name, stands := range map[string]bool{"the first one": false, "one that stands": true} {
		t.Run(name, func(t *testing.T) {
			lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
				f := newFixture(t, dsn)
				f.sandbox("other")
				secret := f.secret("plain", "api.github.com")
				refused := func(id string) lockrace.Operation {
					return lockrace.Operation{Name: "refusal on " + id, Do: func(ctx context.Context) error {
						return f.store.RecordSecretRejection(ctx, &model.SecretRejection{
							ProjectID: "project-1", SecretID: secret.ID, Host: "api.github.com", Reason: model.SecretRejectionReasonUnrefreshable, SandboxID: id,
						})
					}}
				}
				count := int64(2)
				if stands {
					f.must(refused(box).Do(context.Background()))
					count = 3
				}
				return lockrace.Race{Store: f.store, A: refused(box), B: refused("other"), Check: func(t *testing.T) {
					stands, err := f.store.GetSecretRejection(context.Background(), "project-1", secret.ID, "api.github.com")
					if err != nil || stands == nil || stands.Count != count {
						t.Errorf("the refusal is %+v, %v; want it counted %d times", stands, err, count)
					}
				}}
			})
		})
	}
}

// A create that binds two secrets, named in an order of its own, races a write
// of both.
func TestRaceACreatesBindingsAgainstAWriteOfTheirSecrets(t *testing.T) {
	lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
		f := newFixture(t, dsn)
		first, second := f.secret("one", "api.github.com"), f.secret("two", "api.github.com")
		if second.ID < first.ID {
			first, second = second, first
		}
		return lockrace.Race{Store: f.store,
			A: lockrace.Operation{Name: "create", Do: func(ctx context.Context) error {
				_, err := f.sandboxes.CreateSandbox(person(ctx), "project-1", services.CreateSandboxBody{
					HarnessName: serverapi.NewOptString("codex"), PoolId: serverapi.NewOptString("pool-1"),
					Bindings: []serverapi.SandboxBindingInput{
						{Secret: second.ID, Use: serverapi.NewOptBool(true), EnvVar: serverapi.NewOptString("SECOND")},
						{Secret: first.ID, Use: serverapi.NewOptBool(true), EnvVar: serverapi.NewOptString("FIRST")},
					},
				})
				return err
			}},
			B: lockrace.Operation{Name: "write of both secrets", Do: func(ctx context.Context) error {
				return f.store.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
					return txStore.LockSecrets(ctx, "project-1", store.SecretLocks{SecretIDs: []string{second.ID, first.ID, f.login.ID}})
				})
			}},
		}
	})
}
