package sourcecache

import (
	"strings"
	"testing"
)

func TestBoundFailureNamesTheBindingAndTheRemotesAnswer(t *testing.T) {
	bound := []Binding{{ID: "sbd_1", Env: []string{"GH_TOKEN", "GITHUB_TOKEN"}}}
	for _, test := range []struct {
		delivery Delivery
		want     []string
	}{
		{Delivery{Status: NeedsCredential, Host: "github.com", Path: "acme/web.git", Bindings: bound}, []string{"github.com/acme/web.git", "sbd_1 (GH_TOKEN, GITHUB_TOKEN)", "did not accept its credential"}},
		{Delivery{Status: Unreachable, Host: "github.com", Path: "acme/web.git", Bindings: bound}, []string{"sbd_1", "could not be reached"}},
		{Delivery{Status: MissingCommit, Bindings: bound}, []string{"the source's remote", "does not have the commit"}},
		{Delivery{Status: BindingConflict, Host: "github.com", Path: "acme/web", Bindings: append(bound, Binding{ID: "sbd_2"})}, []string{"more than one", "sbd_1 (GH_TOKEN, GITHUB_TOKEN), sbd_2", "remove or narrow"}},
	} {
		got := test.delivery.BoundFailure()
		for _, want := range test.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: %q does not say %q", test.delivery.Status, got, want)
			}
		}
	}
	for _, d := range []Delivery{{Status: NeedsCredential}, {Status: Delivered, Bindings: bound}, {Status: Refreshed, Bindings: bound}} {
		if got := d.BoundFailure(); got != "" {
			t.Errorf("%+v: BoundFailure = %q, want none", d, got)
		}
	}
}
