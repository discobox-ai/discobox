package proxyagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
)

// fakeControlPlane answers the broker's routes the way the real control plane
// does, and records what it was asked.
type fakeControlPlane struct {
	mu          sync.Mutex
	credentials []credentialDoc
	requests    []createCredentialRequestDoc
	// bodies are the requests' bodies as they arrived.
	bodies [][]byte
	// status is what a request's poll answers with.
	status credentialRequestStatusDoc
	// listedFor is the sandbox each list named.
	listedFor []string
	// listedRoutes is the routes parameter each list carried.
	listedRoutes []string
	// refuse, when set, is the status every call is refused with.
	refuse int
	// listBody, when set, is the list's answer as bytes, in place of
	// credentials.
	listBody []byte
}

func newFakeControlPlane(t *testing.T, credentials []credentialDoc) (*controlPlaneCredentials, *fakeControlPlane) {
	t.Helper()
	root := withTestRoot(t)
	fake := &fakeControlPlane{credentials: credentials}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if fake.refuse != 0 {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(fake.refuse)
			_ = json.NewEncoder(w).Encode(map[string]string{"detail": "said by the control plane"})
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandbox-credentials"):
			fake.listedFor = append(fake.listedFor, r.URL.Query().Get("sandboxId"))
			fake.listedRoutes = append(fake.listedRoutes, r.URL.Query().Get("routes"))
			if fake.listBody != nil {
				_, _ = w.Write(fake.listBody)
				return
			}
			_ = json.NewEncoder(w).Encode(listCredentialsDoc{Credentials: fake.credentials})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sandbox-credential-requests"):
			raw, _ := io.ReadAll(r.Body)
			fake.bodies = append(fake.bodies, raw)
			var body createCredentialRequestDoc
			_ = json.Unmarshal(raw, &body)
			fake.requests = append(fake.requests, body)
			_ = json.NewEncoder(w).Encode(credentialRequestStatusDoc{RequestID: "req-1", Status: agentcreds.StatusPending})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/sandbox-credential-requests/"):
			_ = json.NewEncoder(w).Encode(fake.status)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	if err := WriteResolveContext(root, testProjectID, testPoolID, server.URL, "tok"); err != nil {
		t.Fatalf("write resolve context: %v", err)
	}
	return &controlPlaneCredentials{
		contextPath: root.ProxyResolveContextFile(testProjectID, testPoolID),
		client:      server.Client(),
	}, fake
}

// List reports what the control plane says the sandbox the certificate named
// holds, and never anything that could stand for the credential.
func TestListReportsTheCredentialsOfTheCertificatesSandbox(t *testing.T) {
	expires := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	plane, fake := newFakeControlPlane(t, []credentialDoc{
		{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com", "githubcopilot.com"}, SecretID: "sec_1", GrantID: "sgr_1", ExpiresAt: &expires},
		{Name: "github", Hosts: []string{"github.com"}, SecretID: "sec_1", GrantID: "sgr_2", Purpose: agentcreds.PurposeDelegate},
	})
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane}
	got, err := b.List(context.Background(), agentcreds.ListQuery{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := []agentcreds.Credential{
		{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com", "githubcopilot.com"}, ExpiresAt: &expires},
		{Name: "github", Hosts: []string{"github.com"}, Purpose: agentcreds.PurposeDelegate},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("list = %+v, want %+v", got, want)
	}
	if len(fake.listedFor) != 1 || fake.listedFor[0] != "sb-1" {
		t.Fatalf("listed for %v, want the certificate's sandbox", fake.listedFor)
	}
}

// An ask reaches the control plane as the agent sent it, for the sandbox the
// certificate named.
func TestRequestPassesTheAskOn(t *testing.T) {
	plane, fake := newFakeControlPlane(t, nil)
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane}
	status, err := b.Request(context.Background(), agentcreds.RequestBody{
		Name: "github", EnvVar: "GH_TOKEN", Hosts: []string{"api.github.com", "api.githubcopilot.com"},
		Routes:        []string{"api.github.com/graphql graphql=query"},
		Justification: "run copilot", GrantTTLSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if status.RequestID != "req-1" || status.Status != agentcreds.StatusPending || status.Use != nil || status.Delegate != nil {
		t.Fatalf("status = %+v, want the pending request and nothing granted", status)
	}
	want := createCredentialRequestDoc{
		SandboxID: "sb-1", Name: "github", EnvVar: "GH_TOKEN", Hosts: []string{"api.github.com", "api.githubcopilot.com"},
		Routes:        []string{"api.github.com/graphql graphql=query"},
		Justification: "run copilot", GrantTTLSeconds: 3600,
	}
	if len(fake.requests) != 1 || !reflect.DeepEqual(fake.requests[0], want) {
		t.Fatalf("relayed = %+v, want %+v", fake.requests, want)
	}
}

// An ask with both parts and policy files reaches the control plane whole,
// and each policy document as the bytes the sandbox sent: the server parses
// it once (ADR 26-11-02-022 §2), so a document re-encoded here — through a
// map, losing a repeated key — would be a second reading of it.
func TestRequestPassesBothPartsAndTheirDocumentsOn(t *testing.T) {
	plane, fake := newFakeControlPlane(t, nil)
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane}
	useDoc := json.RawMessage(`{"version":1,"description":"pulls","routes":[{"hosts":["api.github.com"],"paths":["/repos/${owner}/${repo}/pulls"]}],"version":1}`)
	delegateDoc := json.RawMessage(`{"version":1,"routes":[{"hosts":["api.github.com"],"methods":["GET"]}]}`)
	ask := agentcreds.RequestBody{
		Name: "github", EnvVar: "GH_TOKEN",
		Policies: []agentcreds.Policy{{File: "roles/submit.json", Args: map[string]string{"owner": "acme", "repo": "web"}, Document: useDoc}},
		Delegate: &agentcreds.DelegatePart{
			Routes:   []string{"GET api.github.com/repos/acme/vm/**"},
			Policies: []agentcreds.Policy{{File: "roles/read.json", Document: delegateDoc}},
		},
		Justification: "manage workers", GrantTTLSeconds: 3600,
	}
	if _, err := b.Request(context.Background(), ask); err != nil {
		t.Fatalf("request: %v", err)
	}
	want := createCredentialRequestDoc{
		SandboxID: "sb-1", Name: "github", EnvVar: "GH_TOKEN",
		Policies: ask.Policies, Delegate: ask.Delegate,
		Justification: "manage workers", GrantTTLSeconds: 3600,
	}
	if len(fake.requests) != 1 || !reflect.DeepEqual(fake.requests[0], want) {
		t.Fatalf("relayed = %+v, want %+v", fake.requests, want)
	}
	for _, doc := range []json.RawMessage{useDoc, delegateDoc} {
		if !strings.Contains(string(fake.bodies[0]), string(doc)) {
			t.Fatalf("relayed body %s does not carry the document %s as sent", fake.bodies[0], doc)
		}
	}
	if strings.Contains(string(fake.bodies[0]), `"purpose"`) {
		t.Fatalf("relayed body %s names a purpose, which a request no longer carries", fake.bodies[0])
	}
}

// A granted request says what the sandbox now holds, as the approver chose it;
// a request still pending or denied says nothing about a credential.
func TestRequestStatusSaysWhatWasGranted(t *testing.T) {
	expires := time.Date(2026, 10, 9, 18, 0, 0, 0, time.UTC)
	plane, fake := newFakeControlPlane(t, nil)
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane}
	fake.status = credentialRequestStatusDoc{
		RequestID: "sreq_1", Status: agentcreds.StatusGranted,
		Use: &credentialRequestPartStatusDoc{
			Status: agentcreds.StatusGranted, ExpiresAt: &expires,
			Name: "github", EnvVar: "GH_TOKEN", Hosts: []string{"api.github.com"},
		},
		Delegate: &credentialRequestPartStatusDoc{Status: agentcreds.StatusDenied},
	}
	got, err := b.RequestStatus(context.Background(), "sreq_1")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	want := agentcreds.RequestStatus{
		RequestID: "sreq_1", Status: agentcreds.StatusGranted,
		Use: &agentcreds.PartStatus{Status: agentcreds.StatusGranted, Credential: &agentcreds.Credential{
			Name: "github", EnvVar: "GH_TOKEN", Hosts: []string{"api.github.com"}, Purpose: agentcreds.PurposeUse, ExpiresAt: &expires,
		}},
		Delegate: &agentcreds.PartStatus{Status: agentcreds.StatusDenied},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("status = %+v, want %+v", got, want)
	}
	if got.Complete() {
		t.Fatal("a request with a part denied reads as complete")
	}
	fake.status = credentialRequestStatusDoc{
		RequestID: "sreq_1", Status: agentcreds.StatusGranted,
		Delegate: &credentialRequestPartStatusDoc{Status: agentcreds.StatusGranted, Name: "github", Hosts: []string{"api.github.com"}},
	}
	got, err = b.RequestStatus(context.Background(), "sreq_1")
	if err != nil || got.Use != nil || got.Delegate == nil || got.Delegate.Credential == nil || got.Delegate.Credential.Purpose != agentcreds.PurposeDelegate || !got.Complete() {
		t.Fatalf("delegate-only status = %+v (%v), want a granted delegation and no use part", got, err)
	}
	fake.status = credentialRequestStatusDoc{RequestID: "sreq_1", Status: agentcreds.StatusDenied, Message: "ask for read-only", Use: &credentialRequestPartStatusDoc{Status: agentcreds.StatusDenied}}
	if got, err := b.RequestStatus(context.Background(), "sreq_1"); err != nil || got.Use == nil || got.Use.Credential != nil || got.Message != "ask for read-only" {
		t.Fatalf("denied status = %+v (%v), want no credential and the denial's message", got, err)
	}
}

// A denial's message reaches the sandbox as the control plane says it
// (ADR 26-12-04-993 §4), read from the control plane's own response types so
// the two ends agree on its name.
func TestADenialsMessageReachesTheSandbox(t *testing.T) {
	credential := apimodel.SandboxCredentialRequestStatus{RequestId: "sreq_1", Status: apigen.SandboxCredentialRequestStatusStatusDenied}
	credential.SetMessage(apigen.NewOptString("ask for read-only"))
	var doc credentialRequestStatusDoc
	roundTrip(t, &credential, &doc)
	if got := doc.protocol(); got.Status != agentcreds.StatusDenied || got.Message != "ask for read-only" {
		t.Fatalf("credential status = %+v", got)
	}
	trust := apimodel.SandboxTrustRequestStatus{RequestId: "trq_1", Host: "git.internal:443", Status: apigen.SandboxTrustRequestStatusStatusDenied}
	trust.SetMessage(apigen.NewOptString("use the proxy"))
	var trustDoc trustRequestStatusDoc
	roundTrip(t, &trust, &trustDoc)
	if got := trustDoc.protocol(); got.Status != agentcreds.StatusDenied || got.Message != "use the proxy" {
		t.Fatalf("trust status = %+v", got)
	}
}

func roundTrip(t *testing.T, from json.Marshaler, to any) {
	t.Helper()
	data, err := from.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, to); err != nil {
		t.Fatal(err)
	}
}

// A host refusing a credential reaches the sandbox's list as the control plane
// says it (#1745), read from the control plane's own response type so the
// two ends agree on its shape.
func TestListSaysWhichHostsRefuseACredential(t *testing.T) {
	first := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	last := time.Date(2026, 11, 24, 11, 0, 0, 0, time.UTC)
	answer := apimodel.ListSandboxCredentialsResponse{Credentials: []apimodel.SandboxCredential{
		{Name: "github", EnvVar: "GH_TOKEN", Hosts: []string{"api.github.com"}, SecretId: "sec_1", BindingId: "b_1",
			Rejections: []apimodel.SandboxCredentialRejection{{
				Host: "api.github.com", Reason: apigen.SandboxCredentialRejectionReasonRejectedAfterRefresh, FirstSeenAt: first, LastSeenAt: last,
			}}},
		{Name: "npm", EnvVar: "NPM_TOKEN", Hosts: []string{"registry.npmjs.org"}, SecretId: "sec_2", BindingId: "b_2"},
	}}
	body, err := answer.MarshalJSON()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	plane, fake := newFakeControlPlane(t, nil)
	fake.listBody = body
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane}
	listed, err := b.List(context.Background(), agentcreds.ListQuery{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := []agentcreds.CredentialRejection{{Host: "api.github.com", Reason: agentcreds.RejectionRejectedAfterRefresh, FirstRejectedAt: first, LastRejectedAt: last}}
	if len(listed) != 2 || !reflect.DeepEqual(listed[0].Rejections, want) || listed[1].Rejections != nil {
		t.Fatalf("list = %+v, want github refused at api.github.com and npm not refused", listed)
	}
}

// A credential the sandbox holds raw says so in the list (ADR 26-10-27-840),
// so an agent knows its variable holds the value, or a file's path.
func TestListSaysACredentialIsHeldRaw(t *testing.T) {
	plane, _ := newFakeControlPlane(t, []credentialDoc{
		{Name: "aws", EnvVar: "AWS_SECRET_ACCESS_KEY", Hosts: []string{"amazonaws.com"}, SecretID: "sec_1", Raw: agentcreds.RawFile},
	})
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane}
	listed, err := b.List(context.Background(), agentcreds.ListQuery{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 1 || listed[0].Raw != agentcreds.RawFile {
		t.Fatalf("list = %+v, want the credential held raw in a file", listed)
	}
}

// A value held in its variable is listed with the variable Environment names
// its file in, decided from the same record, so list and env cannot disagree;
// none when a credential is delivered in that name (ADR 26-12-01-794).
func TestListNamesARawValuesFileVariableAsEnvironmentDoes(t *testing.T) {
	root := withTestRoot(t)
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Environment: new(map[string]string{"PG_FILE": "pg_SENTINEL"})}); err != nil {
		t.Fatal(err)
	}
	plane, _ := newFakeControlPlane(t, []credentialDoc{
		{Name: "archil", EnvVar: "ARCHIL_API_KEY", Hosts: []string{"api.archil.com"}, SecretID: "sec_1", Raw: agentcreds.RawEnv},
		{Name: "pg", EnvVar: "PG", Hosts: []string{"db.example.com"}, SecretID: "sec_2", Raw: agentcreds.RawEnv},
		{Name: "aws", EnvVar: "AWS_KEY", Hosts: []string{"amazonaws.com"}, SecretID: "sec_3", Raw: agentcreds.RawFile},
	})
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane, policy: appliedPolicy(t, root.ProxySecretsFile(testProjectID, testPoolID))}
	listed, err := b.List(context.Background(), agentcreds.ListQuery{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := map[string]string{}
	for _, credential := range listed {
		got[credential.Name] = credential.FileVar
	}
	if want := map[string]string{"archil": "ARCHIL_API_KEY_FILE", "pg": "", "aws": ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("file variables = %v, want %v", got, want)
	}
}

// A request a person granted raw says so once granted (ADR 26-10-27-840 §2),
// so the agent waiting on it knows its variable holds the value or a file's
// path rather than a placeholder.
func TestAGrantedRequestSaysItWasGrantedRaw(t *testing.T) {
	granted := credentialRequestStatusDoc{RequestID: "sreq_1", Status: agentcreds.StatusGranted, Use: &credentialRequestPartStatusDoc{
		Status: agentcreds.StatusGranted, Name: "aws", EnvVar: "AWS_SECRET_ACCESS_KEY", Raw: agentcreds.RawEnv,
	}}.protocol()
	if granted.Use == nil || granted.Use.Credential == nil || granted.Use.Credential.Raw != agentcreds.RawEnv {
		t.Fatalf("granted = %+v, want the credential held raw in its variable", granted)
	}
	pending := credentialRequestStatusDoc{RequestID: "sreq_1", Status: agentcreds.StatusPending, Use: &credentialRequestPartStatusDoc{
		Status: agentcreds.StatusPending, Raw: agentcreds.RawEnv,
	}}.protocol()
	if pending.Use == nil || pending.Use.Credential != nil {
		t.Fatalf("pending = %+v, want no credential before it is granted", pending)
	}
}

// How a granted use part was granted reaches the agent (ADR 26-11-03-329
// §4), and nothing is said of it before it is granted.
func TestAGrantedRequestSaysHowItWasGranted(t *testing.T) {
	granted := credentialRequestStatusDoc{RequestID: "sreq_1", Status: agentcreds.StatusGranted, Use: &credentialRequestPartStatusDoc{
		Status: agentcreds.StatusGranted, Name: "github", EnvVar: "GH_TOKEN", GrantedAs: agentcreds.GrantedAsAdd,
	}}.protocol()
	if granted.Use == nil || granted.Use.GrantedAs != agentcreds.GrantedAsAdd {
		t.Fatalf("granted = %+v, want it said to be an addition", granted)
	}
	pending := credentialRequestStatusDoc{RequestID: "sreq_1", Status: agentcreds.StatusPending, Use: &credentialRequestPartStatusDoc{
		Status: agentcreds.StatusPending, GrantedAs: agentcreds.GrantedAsAdd,
	}}.protocol()
	if pending.Use == nil || pending.Use.GrantedAs != "" {
		t.Fatalf("pending = %+v, want nothing said of how before it is granted", pending)
	}
}

// A refusal reaches the sandbox as a refusal, in the control plane's words,
// rather than as an outage two hops away.
func TestAControlPlaneRefusalIsADenial(t *testing.T) {
	plane, fake := newFakeControlPlane(t, nil)
	fake.refuse = http.StatusForbidden
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane}
	_, err := b.RequestStatus(context.Background(), "sreq_other")
	if !errors.Is(err, agentcreds.ErrDenied) || !strings.Contains(err.Error(), "said by the control plane") {
		t.Fatalf("err = %v, want a denial carrying the control plane's sentence", err)
	}
}

// A 401 is the control plane not taking the pool's own assertion, which says
// nothing of the sandbox's request: the sandbox is told to try again, not that
// it was refused (ADR 26-11-17-078 §3).
func TestAControlPlane401IsUnavailable(t *testing.T) {
	plane, fake := newFakeControlPlane(t, nil)
	fake.refuse = http.StatusUnauthorized
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane}
	_, err := b.RequestStatus(context.Background(), "sreq_other")
	if err == nil || agentcreds.Code(err) != agentcreds.CodeUnavailable {
		t.Fatalf("err = %v (code %q), want unavailable", err, agentcreds.Code(err))
	}
}

// Before the pool agent has written its first assertion, the broker says try
// again, as the resolver holds a request it cannot yet resolve.
func TestABrokerWithNoCredentialYetIsUnavailable(t *testing.T) {
	root := withTestRoot(t)
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: newControlPlaneCredentials(root, testProjectID, testPoolID)}
	_, err := b.RequestStatus(context.Background(), "sreq_other")
	if err == nil || agentcreds.Code(err) != agentcreds.CodeUnavailable {
		t.Fatalf("err = %v (code %q), want unavailable", err, agentcreds.Code(err))
	}
}

// appliedPolicy is a publisher whose proxy has taken SecretsFile as it
// stands at path.
func appliedPolicy(t *testing.T, path string) *policyPublisher {
	t.Helper()
	doc, _, err := readSecretsDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	return &policyPublisher{file: doc, applied: doc}
}

// The environment read is the calling sandbox's credential variables and the
// sentinel delivered in each, as the proxy last took them, and nobody else's.
func TestEnvironmentIsTheCertificatesSandboxsCredentialVariables(t *testing.T) {
	root := withTestRoot(t)
	for sandboxID, env := range map[string]map[string]string{"sb-1": {"GH_TOKEN": "ghp_SENTINEL"}, "sb-2": {"NPM_TOKEN": "npm_SENTINEL"}} {
		var sentinels []string
		for _, sentinel := range env {
			sentinels = append(sentinels, sentinel)
		}
		if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, sandboxID, SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: sentinels}}); err != nil {
			t.Fatal(err)
		}
		if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, sandboxID, SandboxPolicy{Environment: new(env)}); err != nil {
			t.Fatal(err)
		}
	}
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	got, err := (&credentialBroker{sandboxID: "sb-1", policy: appliedPolicy(t, path)}).Environment(context.Background())
	if err != nil {
		t.Fatalf("environment: %v", err)
	}
	if !reflect.DeepEqual(got, map[string]string{"GH_TOKEN": "ghp_SENTINEL"}) {
		t.Fatalf("environment = %v, want sb-1's alone", got)
	}
	if got, err := (&credentialBroker{sandboxID: "sb-3", policy: appliedPolicy(t, path)}).Environment(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("a sandbox with no credentials read %v (%v), want none", got, err)
	}
	if err := RemoveSandboxPolicy(t.Context(), root, testProjectID, testPoolID, "sb-1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := (&credentialBroker{sandboxID: "sb-1", policy: appliedPolicy(t, path)}).Environment(context.Background()); len(got) != 0 {
		t.Fatalf("environment = %v after the sandbox's policy was removed, want none", got)
	}
}

// A raw value delivered in its variable reaches only a process the sandbox
// agent starts, never a running harness's tool calls, so the environment read
// names its file in VAR_FILE — the path, never the value, and never VAR —
// unless a credential is delivered in a variable of that name, which keeps it
// (ADR 26-12-01-794). One delivered in a file is its variable and the path.
func TestEnvironmentNamesARawValuesFileWithoutShadowingADeliveredVariable(t *testing.T) {
	root := withTestRoot(t)
	raw := map[string]RawSentinel{
		"RAW-ENV":       {EnvName: "ARCHIL_API_KEY", Delivery: sandboxconfig.RawDeliveryEnv},
		"RAW-FILE":      {EnvName: "AWS_KEY", Delivery: sandboxconfig.RawDeliveryFile},
		"RAW-SHADOWED":  {EnvName: "NPM_TOKEN", Delivery: sandboxconfig.RawDeliveryEnv},
		"RAW-BY-RAW":    {EnvName: "PG", Delivery: sandboxconfig.RawDeliveryEnv},
		"RAW-PG-FILE":   {EnvName: "PG_FILE", Delivery: sandboxconfig.RawDeliveryEnv},
		"RAW-BY-FILEDV": {EnvName: "S3", Delivery: sandboxconfig.RawDeliveryEnv},
		"RAW-S3-FILE":   {EnvName: "S3_FILE", Delivery: sandboxconfig.RawDeliveryFile},
	}
	grants := map[string][]secretroute.Grant{}
	for sentinel := range raw {
		grants[sentinel] = anyHost
	}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"npm_SENTINEL"}, Raw: raw, Grants: grants}}); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Environment: new(map[string]string{"NPM_TOKEN_FILE": "npm_SENTINEL"})}); err != nil {
		t.Fatal(err)
	}
	got, err := (&credentialBroker{sandboxID: "sb-1", policy: appliedPolicy(t, root.ProxySecretsFile(testProjectID, testPoolID))}).Environment(context.Background())
	if err != nil {
		t.Fatalf("environment: %v", err)
	}
	want := map[string]string{
		"ARCHIL_API_KEY_FILE": sandboxconfig.RawSecretPath("ARCHIL_API_KEY"),
		"AWS_KEY":             sandboxconfig.RawSecretPath("AWS_KEY"),
		"NPM_TOKEN_FILE":      "npm_SENTINEL",
		"S3_FILE":             sandboxconfig.RawSecretPath("S3_FILE"),
		"PG_FILE_FILE":        sandboxconfig.RawSecretPath("PG_FILE"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("environment = %v, want %v", got, want)
	}
}

// unreachableControlPlane is a client of a control plane the pool cannot
// reach: its transport dials a unix socket nothing listens on, as the pool's
// does when the server is down.
func unreachableControlPlane(t *testing.T) (*controlPlaneCredentials, string) {
	t.Helper()
	plane, _ := newFakeControlPlane(t, nil)
	socket := filepath.Join(t.TempDir(), "server.sock")
	plane.client = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}
	return plane, socket
}

// A control plane the pool cannot reach is reported to the sandbox as just
// that, on every call that goes to it: the pool's own dial detail (a host
// socket path, a host URL) is host layout the sandbox can neither use nor be
// told. It is unavailable, which a waiting client polls through rather than
// ending on, and the detail is in the pool's log instead.
func TestAnUnreachableControlPlaneTellsTheSandboxNoHostDetail(t *testing.T) {
	plane, socket := unreachableControlPlane(t)
	var logged bytes.Buffer
	b := &credentialBroker{
		sandboxID:   "sb-1",
		controlPlan: plane,
		trusts:      newHostTrusts(nil, plane, nil, nil),
		logger:      slog.New(slog.NewJSONHandler(&logged, nil)),
	}
	ctx := context.Background()
	calls := map[string]func() error{
		"List": func() error { _, err := b.List(ctx, agentcreds.ListQuery{}); return err },
		"Request": func() error {
			_, err := b.Request(ctx, agentcreds.RequestBody{Name: "github", EnvVar: "GH_TOKEN", Hosts: []string{"api.github.com"}})
			return err
		},
		"RequestStatus":      func() error { _, err := b.RequestStatus(ctx, "sreq_1"); return err },
		"Trusts":             func() error { _, err := b.Trusts(ctx); return err },
		"TrustRequestStatus": func() error { _, err := b.TrustRequestStatus(ctx, "treq_1"); return err },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			logged.Reset()
			err := call()
			if code := agentcreds.Code(err); code != agentcreds.CodeUnavailable {
				t.Errorf("code = %q, want %q", code, agentcreds.CodeUnavailable)
			}
			// What the sandbox is sent: the protocol handler writes Message(err).
			sent := agentcreds.Message(err)
			if want := "the control plane is not reachable from the pool right now"; sent != want {
				t.Errorf("message sent to the sandbox = %q, want %q", sent, want)
			}
			for _, leak := range []string{socket, "dial unix", "/api/pool-agent/"} {
				if strings.Contains(sent, leak) {
					t.Errorf("message sent to the sandbox = %q, names host detail %q", sent, leak)
				}
			}
			// Read the logged error back as its value: a rendered line
			// escapes it, and a Windows path's backslashes with it.
			var line struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(logged.Bytes(), &line); err != nil || !strings.Contains(line.Error, socket) {
				t.Errorf("pool log = %q, want one line whose error names %q", logged.String(), socket)
			}
		})
	}
}

// The pool's own callers of the control plane keep the cause: the host trusts
// loop logs why its refresh failed, not the sentence the sandbox is told.
func TestAnUnreachableControlPlaneKeepsItsCauseForThePool(t *testing.T) {
	plane, socket := unreachableControlPlane(t)
	_, err := plane.listPoolHostTrusts(context.Background())
	if !errors.Is(err, errControlPlaneUnreachable) || !strings.Contains(err.Error(), socket) {
		t.Errorf("listPoolHostTrusts error = %v, want it unreachable and naming %q", err, socket)
	}
}

// A sandbox that hung up is not the control plane being unreachable: nothing
// is logged for it.
func TestASandboxThatHungUpLogsNothing(t *testing.T) {
	plane, _ := unreachableControlPlane(t)
	var logged bytes.Buffer
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane, logger: slog.New(slog.NewTextHandler(&logged, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.RequestStatus(ctx, "sreq_1"); !errors.Is(err, errControlPlaneUnreachable) {
		t.Errorf("RequestStatus error = %v, want %v", err, errControlPlaneUnreachable)
	}
	if logged.Len() != 0 {
		t.Errorf("pool log = %q, want nothing for a sandbox that hung up", logged.String())
	}
}

// A control plane that answers with a body the pool cannot decode did answer:
// that is not reported as unreachable, to the sandbox or in the pool's log.
func TestAnUndecodableAnswerIsNotUnreachable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"requestId": 7}`)
	}))
	t.Cleanup(server.Close)
	root := withTestRoot(t)
	if err := WriteResolveContext(root, testProjectID, testPoolID, server.URL, "tok"); err != nil {
		t.Fatalf("write resolve context: %v", err)
	}
	plane := &controlPlaneCredentials{contextPath: root.ProxyResolveContextFile(testProjectID, testPoolID), client: server.Client()}
	var logged bytes.Buffer
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane, logger: slog.New(slog.NewTextHandler(&logged, nil))}
	_, err := b.RequestStatus(context.Background(), "sreq_1")
	if err == nil {
		t.Fatal("RequestStatus decoded a request id that is a number")
	}
	if errors.Is(err, errControlPlaneUnreachable) {
		t.Errorf("error = %v, want it not reported as unreachable", err)
	}
	if logged.Len() != 0 {
		t.Errorf("pool log = %q, want no 'no answer' line for an answer", logged.String())
	}
}

// Routes are asked of the control plane only when the sandbox asked, and reach
// it as the control plane says them, read from the control plane's own
// response type so the two ends agree on their shape. A control plane that
// sends none leaves them unreported.
func TestListCarriesRoutesOnlyWhenAsked(t *testing.T) {
	lists := []apimodel.SandboxCredentialRouteList{{Source: agentcreds.RouteSourceSecret, Routes: []string{"api.github.com"}}, {Source: agentcreds.RouteSourceBinding, Routes: []string{}}}
	answer := apimodel.ListSandboxCredentialsResponse{Credentials: []apimodel.SandboxCredential{
		{Name: "github", EnvVar: "GH_TOKEN", Hosts: []string{"api.github.com"}, SecretId: "sec_1", BindingId: "b_1",
			Grants: []apimodel.SandboxCredentialGrant{{BindingId: "b_1", Hosts: []string{"api.github.com"}, RouteLists: lists}}},
		{Name: "npm", Hosts: []string{"registry.npmjs.org"}, SecretId: "sec_2", BindingId: "b_2", RouteLists: lists[:1],
			Purpose: apigen.NewOptSandboxCredentialPurpose(apigen.SandboxCredentialPurposeDelegate)},
		{Name: "old", EnvVar: "OLD", Hosts: []string{"old.example.com"}, SecretId: "sec_3", BindingId: "b_3",
			Grants: []apimodel.SandboxCredentialGrant{{BindingId: "b_3", Hosts: []string{"old.example.com"}}}},
	}}
	body, err := answer.MarshalJSON()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	plane, fake := newFakeControlPlane(t, nil)
	fake.listBody = body
	b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane}
	listed, err := b.List(context.Background(), agentcreds.ListQuery{Routes: true})
	if err != nil || len(listed) != 3 {
		t.Fatalf("list = %+v (%v)", listed, err)
	}
	want := []agentcreds.RouteList{{Source: agentcreds.RouteSourceSecret, Routes: []string{"api.github.com"}}, {Source: agentcreds.RouteSourceBinding, Routes: []string{}}}
	if got := listed[0].Grants[0].RouteLists; !reflect.DeepEqual(got, want) {
		t.Fatalf("grant's lists = %+v, want %+v", got, want)
	}
	if got := listed[1].RouteLists; !reflect.DeepEqual(got, want[:1]) {
		t.Fatalf("delegation's lists = %+v, want %+v", got, want[:1])
	}
	if got := listed[2].Grants[0].RouteLists; got != nil {
		t.Fatalf("lists = %+v, want none reported", got)
	}
	if _, err := b.List(context.Background(), agentcreds.ListQuery{}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"true", ""}; !reflect.DeepEqual(fake.listedRoutes, want) {
		t.Fatalf("control plane was asked routes %q, want %q", fake.listedRoutes, want)
	}
}
