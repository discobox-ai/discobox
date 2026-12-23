package poolruntime

import (
	"testing"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
	poolclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// A bound pull's answer, as the pool reports it, reaches the server's record
// of the delivery, which words the failure from it.
func TestAPoolsSourceAnswerReachesTheDelivery(t *testing.T) {
	got := deliveryFromPool(poolapimodel.SourceDelivery{Status: sourcecache.Unreachable, Bindings: []poolapimodel.SourceBinding{{ID: "sbd_1"}}, Answer: poolclient.NewOptString(sourcecache.AnswerBlocked)})
	if got.Answer != sourcecache.AnswerBlocked || !got.Bound() {
		t.Fatalf("delivery = %+v, want a bound one answered %q", got, sourcecache.AnswerBlocked)
	}
}
