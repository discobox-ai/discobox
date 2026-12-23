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
		{Delivery{Status: NeedsCredential, Host: "github.com", Path: "acme/web.git", Bindings: bound}, []string{"github.com/acme/web.git", "sbd_1 (GH_TOKEN, GITHUB_TOKEN)", "did not accept its credential", "fix the binding"}},
		{Delivery{Status: Unreachable, Host: "github.com", Path: "acme/web.git", Bindings: bound}, []string{"sbd_1", "could not be reached", "the binding may not be the cause"}},
		{Delivery{Status: Unreachable, Answer: AnswerNotFound, Host: "github.com", Path: "acme/web.git", Bindings: bound}, []string{"does not exist", "cannot see it (HTTP 404)", "check the source's address"}},
		{Delivery{Status: Unreachable, Answer: AnswerForbidden, Host: "github.com", Path: "acme/web.git", Bindings: bound}, []string{"refused the binding's credential access", "(HTTP 403)", "fix the binding"}},
		{Delivery{Status: Unreachable, Answer: AnswerBlocked, Host: "github.com", Path: "acme/web.git", Bindings: bound}, []string{"the pool's proxy blocked the fetch", "egress rules"}},
		{Delivery{Status: MissingCommit, Bindings: bound}, []string{"the source's remote", "does not have the commit", "push that commit"}},
		{Delivery{Status: BindingConflict, Host: "github.com", Path: "acme/web", Bindings: append(bound, Binding{ID: "sbd_2"})}, []string{"more than one", "sbd_1 (GH_TOKEN, GITHUB_TOKEN), sbd_2", "remove or narrow"}},
	} {
		got := test.delivery.BoundFailure()
		for _, want := range test.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: %q does not say %q", test.delivery.Status, got, want)
			}
		}
	}
	for _, d := range []Delivery{
		{Status: Unreachable, Bindings: bound},
		{Status: Unreachable, Answer: AnswerNotFound, Bindings: bound},
		{Status: Unreachable, Answer: AnswerBlocked, Bindings: bound},
		{Status: MissingCommit, Bindings: bound},
	} {
		if got := d.BoundFailure(); strings.Contains(got, "fix the binding") {
			t.Errorf("%s/%s: %q sends a person to fix the binding, which is not the likely cause", d.Status, d.Answer, got)
		}
	}
	for _, d := range []Delivery{{Status: NeedsCredential}, {Status: Delivered, Bindings: bound}, {Status: Refreshed, Bindings: bound}, {Status: MissingBranch, Bindings: bound}} {
		if got := d.BoundFailure(); got != "" {
			t.Errorf("%+v: BoundFailure = %q, want none", d, got)
		}
	}
}
