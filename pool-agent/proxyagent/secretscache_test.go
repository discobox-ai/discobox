package proxyagent

import (
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/proxy/egress"
)

// same reports whether two reads answered from one parse.
func same(a, b secretsDoc) bool {
	return reflect.ValueOf(a.Clients).Pointer() == reflect.ValueOf(b.Clients).Pointer()
}

func mustReadSecrets(t *testing.T, path string) secretsDoc {
	t.Helper()
	doc, _, err := readSecretsDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func setSentinelsOf(t *testing.T, root layout.Root, sandboxID string, sentinels ...string) {
	t.Helper()
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, sandboxID, SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: sentinels}}); err != nil {
		t.Fatal(err)
	}
}

// SecretsFile holds every sandbox's routes, and its readers want one sandbox's
// entry, so a version of it is parsed once however often it is read.
func TestSecretsFileIsParsedOncePerVersion(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	setSentinelsOf(t, root, "sb-1", "SENT-A")

	first := mustReadSecrets(t, path)
	if !same(first, mustReadSecrets(t, path)) {
		t.Fatal("an unchanged file was parsed again")
	}

	setSentinelsOf(t, root, "sb-2", "SENT-B")
	second := mustReadSecrets(t, path)
	if same(first, second) || len(second.Clients["sb-2"]) != 1 {
		t.Fatalf("the replaced file read as %v", second.Clients)
	}
	// The write changed a copy: a reader holding the version before it still
	// holds that version.
	if _, ok := first.Clients["sb-2"]; ok {
		t.Fatal("a write changed the document an earlier read returned")
	}

	// Written in place, as no writer of this pool agent does.
	if err := os.WriteFile(path, []byte(`{"version":5,"clients":{"sb-3":["SENT-C"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := mustReadSecrets(t, path); len(got.Clients) != 1 || len(got.Clients["sb-3"]) != 1 {
		t.Fatalf("a file written in place read as %v", got.Clients)
	}

	if err := os.WriteFile(path, []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, _, err := readSecretsDoc(path); err == nil {
			t.Fatal("a file that does not parse read as the version before it")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := mustReadSecrets(t, path); len(got.Clients) != 0 {
		t.Fatalf("a removed file read as %v", got.Clients)
	}
}

// A writer changes a clone of the document every reader shares, so a map of it
// that clone does not copy would be written under them.
func TestSecretsDocCloneCopiesEveryMap(t *testing.T) {
	var doc secretsDoc
	fields := reflect.ValueOf(&doc).Elem()
	for i := range fields.NumField() {
		if field := fields.Field(i); field.Kind() == reflect.Map {
			field.Set(reflect.MakeMap(field.Type()))
		}
	}
	copied := reflect.ValueOf(doc.clone())
	for i := range fields.NumField() {
		if field := fields.Field(i); field.Kind() == reflect.Map && field.Pointer() == copied.Field(i).Pointer() {
			t.Errorf("clone shares %s", fields.Type().Field(i).Name)
		}
	}
}

// What a sandbox is told of its SSH keys is narrowed from the shared document,
// which the narrowing leaves as it was.
func TestSandboxSSHIdentitiesLeavesTheDocumentAlone(t *testing.T) {
	root := layout.ContainerAt(t.TempDir())
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{
		Sentinels: &SandboxSentinels{
			SSH:    map[string]sandboxconfig.SSHIdentity{"ssh-1": {PublicKey: "ssh-ed25519 AAAA", RawFile: "/id", BindingID: "sbd-1"}},
			Grants: map[string][]secretroute.Grant{"ssh-1": {{Lists: [][]secretroute.Route{{{Hosts: []string{"a.example", "b.example"}, SSH: &secretroute.SSH{}}}}}}},
		},
		Egress: &egress.Policy{Passthrough: []string{"a.example"}},
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, err := SandboxSSHIdentities(root, testProjectID, testPoolID, "sb-1")
		if err != nil {
			t.Fatal(err)
		}
		if grants := got["sbd-1"].Grants; len(grants) != 1 || len(grants[0].Lists[0]) != 1 {
			t.Fatalf("identity = %+v", got["sbd-1"])
		}
	}
	doc := mustReadSecrets(t, path)
	if hosts := doc.Routes["sb-1"]["ssh-1"][0].Lists[0][0].Hosts; len(hosts) != 2 || len(doc.SSH["sb-1"]["ssh-1"].Grants) != 0 {
		t.Fatalf("the shared document was changed: hosts %v, identity %+v", hosts, doc.SSH["sb-1"]["ssh-1"])
	}
}
