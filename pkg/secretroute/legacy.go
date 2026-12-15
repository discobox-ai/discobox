package secretroute

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// LegacyRoute is a stored host-and-prefix route. Readers fold retired judge
// references into Blocked before converting the list.
type LegacyRoute struct {
	Host    string
	Path    string
	Blocked bool
}

// RefusingList keeps a required list distinct from a missing binding list.
// An empty host set matches nowhere in both old and new matchers.
func RefusingList() []Route {
	return []Route{{Hosts: []string{}}}
}

// StripRetiredPolicy reads the retired markers on a persisted route.
// Live policy must decode directly into Route.
func StripRetiredPolicy(raw json.RawMessage) (clean json.RawMessage, retired, changed bool, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false, false, err
	}
	if fields == nil {
		return nil, false, false, fmt.Errorf("expected a route object")
	}
	for name, value := range fields {
		switch strings.ToLower(name) {
		case "blocked":
			var blocked bool
			if string(value) == "null" || json.Unmarshal(value, &blocked) != nil {
				return nil, false, false, fmt.Errorf("invalid retired blocked field")
			}
			retired = retired || blocked
		case "use", "useid":
			var use string
			if err := json.Unmarshal(value, &use); err != nil {
				return nil, false, false, fmt.Errorf("invalid retired judge reference")
			}
			retired = retired || strings.TrimSpace(use) != ""
		default:
			continue
		}
		delete(fields, name)
		changed = true
	}
	if !changed {
		return raw, false, false, nil
	}
	clean, err = json.Marshal(fields)
	return clean, retired, true, err
}

// FromLegacyList converts stored host-and-prefix routes without widening.
// A list containing a block or retired judge becomes explicitly refusing.
func FromLegacyList(legacy []LegacyRoute, current []Route) (converted []Route, notes []string) {
	for _, old := range legacy {
		if old.Blocked {
			return RefusingList(), []string{"the list now refuses every request because it contained a blocked or judged route"}
		}
	}
	for _, route := range current {
		converted = appendNew(converted, route)
	}
	for _, old := range legacy {
		route, err := FromLegacy(old.Host, old.Path)
		if err != nil {
			notes = append(notes, "dropped an invalid legacy allow route")
			continue
		}
		converted = appendNew(converted, route)
	}
	if len(legacy)+len(current) > 0 && len(converted) == 0 {
		return RefusingList(), append(notes, "the list now refuses every request because no legacy routes could be converted")
	}
	return converted, notes
}

func appendNew(list []Route, route Route) []Route {
	text := Format(route)
	if slices.ContainsFunc(list, func(r Route) bool { return Format(r) == text }) {
		return list
	}
	return append(list, route)
}
