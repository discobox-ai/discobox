package pools

import (
	"context"
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// What a person may not set on a pool, the operator may (ADR 26-12-14-049 §5).
func TestAPersonsPoolSettingsAreHeldToTheirs(t *testing.T) {
	svc := &Service{endpoints: sandbox.EndpointPolicy{Allowed: []string{"10.0.0.9:3128"}}}
	operator := context.Background()
	person := model.WithPersonWrite(operator)

	proxy := func(mode, http string) apimodel.PoolProxy {
		var input apimodel.PoolProxy
		input.Mode.SetTo(apiclientgen.PoolProxyMode(mode))
		if http != "" {
			input.HTTP.SetTo(http)
		}
		return input
	}
	for name, tc := range map[string]struct {
		input   apimodel.PoolProxy
		refused bool
	}{
		"inherit":          {proxy("inherit", ""), true},
		"direct":           {proxy("direct", ""), false},
		"a private proxy":  {proxy("explicit", "http://10.0.0.1:3128"), true},
		"loopback":         {proxy("explicit", "http://127.0.0.1:3128"), true},
		"an allowed proxy": {proxy("explicit", "http://10.0.0.9:3128"), false},
		"a public proxy":   {proxy("explicit", "http://93.184.216.34:3128"), false},
	} {
		if err := svc.checkPersonProxy(person, tc.input); (err != nil) != tc.refused {
			t.Errorf("a person setting %s: %v", name, err)
		}
		if err := svc.checkPersonProxy(operator, tc.input); err != nil {
			t.Errorf("the operator setting %s: %v", name, err)
		}
	}
	if refuseProfiling(person) == nil || refuseProfiling(operator) != nil {
		t.Error("profiling is the operator's alone")
	}
}
