package harness

import "testing"

func TestRejectionRuleValidateHost(t *testing.T) {
	for host, ok := range map[string]bool{
		"api.example.com":     true,
		"api.example.com.":    true, // the same host, fully qualified
		"API.example.com":     true,
		"api.example.com:443": false,
		"https://example.com": false,
		"example.com/x":       false,
		".":                   false,
		"":                    false,
	} {
		err := RejectionRule{Host: host}.Validate()
		if (err == nil) != ok {
			t.Errorf("RejectionRule{Host: %q}.Validate() = %v, want ok=%v", host, err, ok)
		}
	}
}

// A rule's statuses are the 4xx besides 401 that can say the upstream refused
// the credential (ADR 26-12-01-379 §1): a 401 always does and is never listed,
// a 407 is about the proxy and a 429 is load.
func TestRejectionRuleValidateStatuses(t *testing.T) {
	for name, tc := range map[string]struct {
		statuses []int
		ok       bool
	}{
		"none":         {ok: true},
		"403":          {statuses: []int{403}, ok: true},
		"403 and 402":  {statuses: []int{403, 402}, ok: true},
		"401":          {statuses: []int{401}},
		"407":          {statuses: []int{407}},
		"429":          {statuses: []int{429}},
		"a 5xx":        {statuses: []int{500}},
		"a 3xx":        {statuses: []int{302}},
		"a 2xx":        {statuses: []int{200}},
		"a duplicate":  {statuses: []int{403, 403}},
		"out of range": {statuses: []int{4030}},
	} {
		err := RejectionRule{Host: "api.example.com", Statuses: tc.statuses}.Validate()
		if (err == nil) != tc.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", name, err, tc.ok)
		}
	}
}
