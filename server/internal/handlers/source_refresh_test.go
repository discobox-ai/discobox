package handlers

import (
	"testing"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// A bound refresh's answer reaches the API, and an empty one is left unset.
func TestARefreshsAnswerReachesTheAPI(t *testing.T) {
	out := sourceRefreshToAPI(sourcecache.Refresh{Delivery: sourcecache.Delivery{Status: sourcecache.Unreachable, Bindings: []sourcecache.Binding{{ID: "sbd_1"}}, Answer: sourcecache.AnswerForbidden}})
	if got, ok := out.Answer.Get(); !ok || got != sourcecache.AnswerForbidden {
		t.Fatalf("answer = %q, %v; want %q", got, ok, sourcecache.AnswerForbidden)
	}
	if out := sourceRefreshToAPI(sourcecache.Refresh{Delivery: sourcecache.Delivery{Status: sourcecache.Unreachable}}); out.Answer.IsSet() {
		t.Fatalf("a refresh with no answer set one: %+v", out.Answer)
	}
}
