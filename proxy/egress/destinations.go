package egress

// Destinations is which addresses a proxy may connect to, whatever its allow
// lists admit: one rule for a whole pool, delivered with each sandbox's proxy
// policy (ADR 26-12-14-049 §6).
type Destinations struct {
	// PublicOnly refuses a destination that resolves to an address that is
	// not public.
	PublicOnly bool `json:"publicOnly,omitempty"`
	// Allowed are the hosts the server's operator lets PublicOnly reach all
	// the same, each a HOST or a HOST:PORT.
	Allowed []string `json:"allowed,omitempty"`
	// CheckUpstream holds the upstream proxy to the same rule, for one a
	// person set.
	CheckUpstream bool `json:"checkUpstream,omitempty"`
}

// MergeDestinations is the rule that satisfies every one of rules: restricted
// when any is, and allowing what the restricted ones allow.
func MergeDestinations(rules ...Destinations) Destinations {
	var out Destinations
	seen := map[string]bool{}
	for _, rule := range rules {
		if !rule.PublicOnly {
			continue
		}
		out.PublicOnly = true
		out.CheckUpstream = out.CheckUpstream || rule.CheckUpstream
		for _, host := range rule.Allowed {
			if !seen[host] {
				seen[host] = true
				out.Allowed = append(out.Allowed, host)
			}
		}
	}
	return out
}
