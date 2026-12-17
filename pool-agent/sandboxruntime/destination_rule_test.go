package sandboxruntime

import (
	"reflect"
	"testing"

	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	"github.com/discobox-ai/discobox/proxy/egress"
)

// The rule a create carries is the rule the pool holds, and a create that
// carries none restricts nothing.
func TestDestinationRuleReadsWhatTheCreateCarries(t *testing.T) {
	if got := destinationRule(workerapi.OptDestinations{}); !reflect.DeepEqual(got, egress.Destinations{}) {
		t.Fatalf("no rule = %+v, want none", got)
	}
	got := destinationRule(workerapi.NewOptDestinations(workerapi.Destinations{
		PublicOnly:    workerapi.NewOptBool(true),
		Allowed:       []string{"registry.corp:443"},
		CheckUpstream: workerapi.NewOptBool(true),
	}))
	want := egress.Destinations{PublicOnly: true, Allowed: []string{"registry.corp:443"}, CheckUpstream: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rule = %+v, want %+v", got, want)
	}
}
