package handlers

import (
	"testing"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/model"
	svcapi "github.com/discobox-ai/discobox/server/internal/services"
)

// The API tells a harness that publishes no hook ([]) from one whose bundle
// declares no list (null): `wait --until` refuses every bare hook word on the
// first and checks nothing on the second (ADR 26-12-01-879 §§2–3).
func TestHarnessConfigHookEventsKeepEmptyApartFromUndeclared(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []model.HarnessHookEvent
		null   bool
		want   int
	}{
		{"undeclared", nil, true, 0},
		{"publishes none", []model.HarnessHookEvent{}, false, 0},
		{"declared", []model.HarnessHookEvent{{Name: "agentStop", CanonicalName: "Stop"}}, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := svcapi.Convert[apimodel.HarnessConfig](&model.HarnessConfig{ID: "hc", Slug: "x", Name: "x", HookEvents: tc.events})
			if err != nil {
				t.Fatal(err)
			}
			if body.HookEvents.Null != tc.null || len(body.HookEvents.Value) != tc.want {
				t.Fatalf("hookEvents = %+v, want null=%v and %d events", body.HookEvents, tc.null, tc.want)
			}
			if tc.want > 0 {
				if event := body.HookEvents.Value[0]; event.Name != "agentStop" || event.CanonicalName.Or("") != "Stop" {
					t.Fatalf("event = %+v", event)
				}
			}
		})
	}
}
