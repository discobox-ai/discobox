package proxyagent

import (
	"context"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
)

// takenUp is a publisher whose proxy has taken doc.
func takenUp(doc secretsDoc) *policyPublisher {
	return &policyPublisher{file: doc, applied: doc}
}

// marked is a grant of binding at revision, sending the credential anywhere.
func marked(binding, revision string) secretroute.Grant {
	return secretroute.Grant{Lists: anyHost[0].Lists, Binding: binding, Revision: revision}
}

// grantedUse is a control plane's answer granting the use part in envVar,
// raw as raw, under binding at revision.
func grantedUse(envVar, raw, binding, revision string) credentialRequestStatusDoc {
	return credentialRequestStatusDoc{RequestID: "req-1", Status: agentcreds.StatusGranted, Use: &credentialRequestPartStatusDoc{
		Status: agentcreds.StatusGranted, Name: "github", EnvVar: envVar, Raw: raw, Hosts: []string{"api.github.com"},
		BindingID: binding, BindingRevision: revision,
	}}
}

// A granted use is reported granted only once the proxy holds the binding,
// at the revision the control plane named, on the sentinel in the variable
// or the raw sentinel for it; until then it is delivering, saying what it
// waits on (ADR 26-12-04-514 §2).
func TestRequestStatusIsGrantedOnceTheProxyHoldsTheGrant(t *testing.T) {
	sentinel := secretsDoc{
		Clients:     map[string][]string{"sb-1": {"S-GH"}},
		Environment: map[string]map[string]string{"sb-1": {"GH_TOKEN": "S-GH"}},
		Routes:      map[string]map[string][]secretroute.Grant{"sb-1": {"S-GH": {marked("sbd_1", "r2")}}},
	}
	raw := func(delivery string) secretsDoc {
		return secretsDoc{
			Raw:    map[string]map[string]RawSentinel{"sb-1": {"RAW-1": {EnvName: "DB_PASSWORD", Delivery: delivery}}},
			Routes: map[string]map[string][]secretroute.Grant{"sb-1": {"RAW-1": {marked("sbd_1", "r2")}}},
		}
	}
	for _, tc := range []struct {
		name    string
		applied secretsDoc
		answer  credentialRequestStatusDoc
		want    string
	}{
		{name: "nothing applied yet", applied: secretsDoc{}, answer: grantedUse("GH_TOKEN", "", "sbd_1", "r2"), want: agentcreds.StatusDelivering},
		{name: "a sentinel holding the grant", applied: sentinel, answer: grantedUse("GH_TOKEN", "", "sbd_1", "r2"), want: agentcreds.StatusGranted},
		// A widened route updates the binding in place: the grant at the
		// old revision is the old routes.
		{name: "the binding at an older revision", applied: sentinel, answer: grantedUse("GH_TOKEN", "", "sbd_1", "r3"), want: agentcreds.StatusDelivering},
		// Rebound: the proxy holds the new sentinel, and the variable still
		// holds the old one.
		{name: "a variable holding another sentinel", applied: secretsDoc{
			Clients:     sentinel.Clients,
			Routes:      sentinel.Routes,
			Environment: map[string]map[string]string{"sb-1": {"GH_TOKEN": "S-OLD"}},
		}, answer: grantedUse("GH_TOKEN", "", "sbd_1", "r2"), want: agentcreds.StatusDelivering},
		{name: "a raw value in its variable", applied: raw(sandboxconfig.RawDeliveryEnv), answer: grantedUse("DB_PASSWORD", agentcreds.RawEnv, "sbd_1", "r2"), want: agentcreds.StatusGranted},
		{name: "a raw value in a file", applied: raw(sandboxconfig.RawDeliveryFile), answer: grantedUse("DB_PASSWORD", agentcreds.RawFile, "sbd_1", "r2"), want: agentcreds.StatusGranted},
		{name: "a raw value delivered otherwise", applied: raw(sandboxconfig.RawDeliveryEnv), answer: grantedUse("DB_PASSWORD", agentcreds.RawFile, "sbd_1", "r2"), want: agentcreds.StatusDelivering},
		// A control plane from before marks names nothing to look for.
		{name: "an answer with no mark", applied: secretsDoc{}, answer: grantedUse("GH_TOKEN", "", "", ""), want: agentcreds.StatusGranted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plane, fake := newFakeControlPlane(t, nil)
			fake.status = tc.answer
			b := &credentialBroker{sandboxID: "sb-1", controlPlan: plane, policy: takenUp(tc.applied)}
			got, err := b.RequestStatus(context.Background(), "req-1")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.want || got.Use.Status != tc.want {
				t.Fatalf("status = %q, use %q; want %q", got.Status, got.Use.Status, tc.want)
			}
			credential := got.Use.Credential
			undelivered := tc.want == agentcreds.StatusDelivering
			if (credential.Delivery == agentcreds.DeliveryPending) != undelivered || (credential.Awaiting != "") != undelivered {
				t.Fatalf("credential = %+v; delivering %v", credential, undelivered)
			}
		})
	}
}

// Another sandbox's grant is not this one's, though it is the same binding.
func TestRequestStatusReadsOnlyTheCallersSandbox(t *testing.T) {
	plane, fake := newFakeControlPlane(t, nil)
	fake.status = grantedUse("GH_TOKEN", "", "sbd_1", "r2")
	other := secretsDoc{
		Clients: map[string][]string{"sb-2": {"S-GH"}},
		Routes:  map[string]map[string][]secretroute.Grant{"sb-2": {"S-GH": {marked("sbd_1", "r2")}}},
	}
	got, err := (&credentialBroker{sandboxID: "sb-1", controlPlan: plane, policy: takenUp(other)}).RequestStatus(context.Background(), "req-1")
	if err != nil || got.Status != agentcreds.StatusDelivering {
		t.Fatalf("status = %+v, %v; want delivering", got, err)
	}
}

// A delegate part delivers nothing to the sandbox, so it is granted as it is
// answered, and a denied part is never held back.
func TestRequestStatusHoldsBackOnlyAGrantedUse(t *testing.T) {
	plane, fake := newFakeControlPlane(t, nil)
	fake.status = credentialRequestStatusDoc{RequestID: "req-1", Status: agentcreds.StatusGranted,
		Use:      &credentialRequestPartStatusDoc{Status: agentcreds.StatusDenied},
		Delegate: &credentialRequestPartStatusDoc{Status: agentcreds.StatusGranted, Name: "github", Hosts: []string{"github.com"}},
	}
	got, err := (&credentialBroker{sandboxID: "sb-1", controlPlan: plane, policy: takenUp(secretsDoc{})}).RequestStatus(context.Background(), "req-1")
	if err != nil || got.Status != agentcreds.StatusGranted || got.Delegate.Status != agentcreds.StatusGranted || got.Use.Status != agentcreds.StatusDenied {
		t.Fatalf("status = %+v, %v", got, err)
	}
}

// List marks a credential pending delivery while any of its grants is not
// held by the proxy — an addition granted beside a binding it holds
// included — and never a delegation, which delivers nothing.
func TestListMarksACredentialWhoseGrantsTheProxyLacks(t *testing.T) {
	plane, _ := newFakeControlPlane(t, []credentialDoc{
		{Name: "github", EnvVar: "GH_TOKEN", Grants: []credentialGrantDoc{
			{BindingID: "sbd_1", BindingRevision: "r2", Hosts: []string{"api.github.com"}},
			{BindingID: "sbd_2", BindingRevision: "r1", Hosts: []string{"uploads.github.com"}, Adds: true},
		}},
		{Name: "npm", EnvVar: "NPM_TOKEN", Grants: []credentialGrantDoc{{BindingID: "sbd_3", BindingRevision: "r1", Hosts: []string{"registry.npmjs.org"}}}},
		{Name: "github", Purpose: agentcreds.PurposeDelegate, Hosts: []string{"github.com"}},
	})
	applied := secretsDoc{
		Clients:     map[string][]string{"sb-1": {"S-GH", "S-NPM"}},
		Environment: map[string]map[string]string{"sb-1": {"GH_TOKEN": "S-GH", "NPM_TOKEN": "S-NPM"}},
		Routes: map[string]map[string][]secretroute.Grant{"sb-1": {
			"S-GH":  {marked("sbd_1", "r2")},
			"S-NPM": {marked("sbd_3", "r1")},
		}},
	}
	got, err := (&credentialBroker{sandboxID: "sb-1", controlPlan: plane, policy: takenUp(applied)}).List(context.Background(), agentcreds.ListQuery{})
	if err != nil {
		t.Fatal(err)
	}
	pending := map[string]bool{}
	for _, credential := range got {
		pending[credential.Name+"/"+credential.Purpose] = credential.Delivery == agentcreds.DeliveryPending && credential.Awaiting != ""
	}
	want := map[string]bool{"github/": true, "npm/": false, "github/delegate": false}
	if !reflect.DeepEqual(pending, want) {
		t.Fatalf("pending = %v, want %v", pending, want)
	}
}

// The environment read leaves out a variable whose sentinel the proxy does
// not swap yet: handed to a process, it would be sent unswapped.
func TestEnvironmentLeavesOutASentinelTheProxyDoesNotSwap(t *testing.T) {
	applied := secretsDoc{
		Clients:     map[string][]string{"sb-1": {"S-GH"}},
		Environment: map[string]map[string]string{"sb-1": {"GH_TOKEN": "S-GH", "NPM_TOKEN": "S-NPM"}},
	}
	got, err := (&credentialBroker{sandboxID: "sb-1", policy: takenUp(applied)}).Environment(context.Background())
	if err != nil || !reflect.DeepEqual(got, map[string]string{"GH_TOKEN": "S-GH"}) {
		t.Fatalf("environment = %v, %v; want GH_TOKEN alone", got, err)
	}
}

// What the broker reads is what the proxy took, not the file ahead of it: a
// document read but not yet applied delivers nothing.
func TestAppliedIsWhatTheProxyTook(t *testing.T) {
	p := &policyPublisher{file: secretsDoc{Clients: map[string][]string{"sb-1": {"S-GH"}}}}
	if got := p.appliedDoc(); len(got.Clients) != 0 {
		t.Fatalf("applied = %+v before any apply", got)
	}
	if got := (*policyPublisher)(nil).appliedDoc(); got.Clients != nil {
		t.Fatalf("a nil publisher applied %+v", got)
	}
}

// A grant's mark survives SecretsFile as the pool agent writes it and reads
// it back, body routes moved aside included, so what the proxy takes from the
// file is what the broker looks for.
func TestAGrantsMarkSurvivesSecretsFile(t *testing.T) {
	root := withTestRoot(t)
	grant := secretroute.Grant{Lists: [][]secretroute.Route{{
		{Hosts: []string{"api.github.com"}},
		{Hosts: []string{"uploads.github.com"}, Body: &secretroute.Body{Places: []string{"/token"}}},
	}}, Binding: "sbd_1", Revision: "2026-12-04T10:00:00.123456Z"}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"S-GH"}, Grants: map[string][]secretroute.Grant{"S-GH": {grant}}}}); err != nil {
		t.Fatal(err)
	}
	doc, _, err := readSecretsDoc(root.ProxySecretsFile(testProjectID, testPoolID))
	if err != nil {
		t.Fatal(err)
	}
	got := doc.Routes["sb-1"]["S-GH"]
	if len(got) != 1 || got[0].Binding != "sbd_1" || got[0].Revision != grant.Revision || len(got[0].Lists[0]) != 2 {
		t.Fatalf("grants = %+v", got)
	}
	if awaiting := undelivered(doc, "sb-1", "GH_TOKEN", "", false, []grantMark{{binding: "sbd_1", revision: grant.Revision}}); awaiting != "" {
		t.Fatalf("the grant read back is undelivered: %s", awaiting)
	}
}

// An SSH identity is held under its handle, never as a sentinel the sandbox
// is sent, so its grant is delivered once the proxy holds it on that handle
// for an identity the sandbox has, and not before.
func TestAnSSHIdentitysGrantIsDeliveredOnItsHandle(t *testing.T) {
	root := withTestRoot(t)
	grant := secretroute.Grant{Lists: [][]secretroute.Route{{{Hosts: []string{"github.com"}}}}, Binding: "sbd_ssh", Revision: "2026-12-08T10:00:00.123456Z"}
	mark := []grantMark{{binding: "sbd_ssh", revision: grant.Revision}}
	if awaiting := undelivered(secretsDoc{}, "sb-1", "", "", true, mark); awaiting == "" {
		t.Fatal("an SSH identity the proxy does not hold yet reads delivered")
	}
	ssh := map[string]sandboxconfig.SSHIdentity{"ssh-1": {PublicKey: "ssh-ed25519 AAAA", BindingID: "sbd_ssh"}}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Grants: map[string][]secretroute.Grant{"ssh-1": {grant}}, SSH: ssh}}); err != nil {
		t.Fatal(err)
	}
	doc, _, err := readSecretsDoc(root.ProxySecretsFile(testProjectID, testPoolID))
	if err != nil {
		t.Fatal(err)
	}
	if awaiting := undelivered(doc, "sb-1", "", "", true, mark); awaiting != "" {
		t.Fatalf("the SSH identity's grant read back is undelivered: %s", awaiting)
	}
	if awaiting := undelivered(doc, "sb-2", "", "", true, mark); awaiting == "" {
		t.Fatal("another sandbox's SSH identity reads delivered")
	}
}
