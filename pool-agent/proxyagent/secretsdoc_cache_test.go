package proxyagent

import (
	"os"
	"reflect"
	"testing"
	"time"
)

func TestSecretsDocIsParsedOncePerContent(t *testing.T) {
	path := t.TempDir() + "/secrets.json"
	// Every content here has one length and one mtime, so only the bytes tell
	// them apart.
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	load := func() secretsDoc {
		t.Helper()
		doc, _, err := loadSecretsDoc(path)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	same := func(a, b secretsDoc) bool {
		return reflect.ValueOf(a.Clients).UnsafePointer() == reflect.ValueOf(b.Clients).UnsafePointer()
	}

	write(`{"version":5,"clients":{"sb-1":["ONE"]}}`)
	first := load()
	if !same(first, load()) {
		t.Fatal("an unchanged file was parsed again")
	}

	write(`{"version":5,"clients":{"sb-1":["TWO"]}}`)
	if got := load().Clients["sb-1"]; !reflect.DeepEqual(got, []string{"TWO"}) {
		t.Fatalf("clients after a change = %v, want [TWO]", got)
	}
	if got := first.Clients["sb-1"]; !reflect.DeepEqual(got, []string{"ONE"}) {
		t.Fatalf("the document read before the change now holds %v", got)
	}

	write(`{"version":5,"clients":{"sb-1":["TWO"]}]`)
	if _, _, err := loadSecretsDoc(path); err == nil {
		t.Fatal("a file that does not parse was answered from the last one that did")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := load().Clients; len(got) != 0 {
		t.Fatalf("clients with no file = %v, want none", got)
	}
}

// A map an update can write to must be its own, or it changes the document
// every reader in the process holds.
func TestSecretsDocForUpdateSharesNoMap(t *testing.T) {
	var held secretsDoc
	fields := reflect.ValueOf(&held).Elem()
	for i := range fields.NumField() {
		if field := fields.Field(i); field.Kind() == reflect.Map {
			field.Set(reflect.MakeMap(field.Type()))
		}
	}
	updated := reflect.ValueOf(held.forUpdate())
	for i := range fields.NumField() {
		if fields.Field(i).Kind() == reflect.Map && updated.Field(i).UnsafePointer() == fields.Field(i).UnsafePointer() {
			t.Errorf("forUpdate shares %s with the held document", fields.Type().Field(i).Name)
		}
	}
}
