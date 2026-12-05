package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/pkg/secretroute"
)

type approvalRouteRow struct {
	protocol                             int
	host, method, path, operation, names string
	blocked                              bool
}

func approvalRouteCells(routes []secretroute.Route) []approvalRouteRow {
	var rows []approvalRouteRow
	for _, route := range routes {
		base := approvalRouteRow{method: strings.Join(route.Methods, ","), blocked: route.Blocked}
		if base.method == "" {
			base.method = "*"
		}
		operations := []string{""}
		switch {
		case route.GraphQL != nil:
			base.protocol = 1
			operations = route.GraphQL.Operations
			if len(operations) == 0 {
				operations = []string{"*"}
			}
			base.names = strings.Join(route.GraphQL.Fields, ",")
			if base.names == "" {
				base.names = "*"
			}
		case route.MCP != nil:
			base.protocol = 2
			base.names = strings.Join(route.MCP.Tools, ",")
			if base.names == "" {
				base.names = "*"
			}
		case route.Body != nil:
			// The exact places the credential is swapped at: an approval
			// shows every one, since each is somewhere it goes.
			base.protocol = 3
			base.names = strings.Join(route.Body.Places, ",")
		case route.WebSocket != nil:
			// Each message place in plain words, its pointer and every
			// condition, and "in any message" for one with none: what
			// the approver lets the credential be sent as.
			base.protocol = 4
			operations = nil
			for _, place := range route.WebSocket.Places {
				operations = append(operations, place.Describe())
			}
		}
		paths := route.Paths
		if len(paths) == 0 {
			paths = []string{"*"}
		}
		for _, host := range route.Hosts {
			for _, path := range paths {
				for _, op := range operations {
					row := base
					row.host = host
					row.path = path
					row.operation = op
					rows = append(rows, row)
				}
			}
		}
	}
	slices.SortStableFunc(rows, func(a, b approvalRouteRow) int {
		if c := cmp.Compare(a.protocol, b.protocol); c != 0 {
			return c
		}
		for _, pair := range [][2]string{{a.host, b.host}, {a.path, b.path}, {a.method, b.method}, {a.operation, b.operation}, {a.names, b.names}} {
			if c := cmp.Compare(pair[0], pair[1]); c != 0 {
				return c
			}
		}
		return cmp.Compare(fmt.Sprint(a.blocked), fmt.Sprint(b.blocked))
	})
	return slices.Compact(rows)
}

// Keep use/delegation boundaries, then protocol order and host groups inside
// each. GraphQL/MCP methods are shown only when at least one is restricted.
func approvalRouteSection(label string, part *RequestPart) section {
	sec := section{label: label}
	if part == nil {
		sec.lines = []line{{text: "not requested", tone: toneDim}}
		return sec
	}
	if !approvalTableFits(part.Routes) {
		sec.lines = append(sec.lines, line{text: "Large route set · compact notation preserves every host, path and protocol restriction.", tone: toneDim})
		for _, r := range part.Routes {
			tone := toneAccent
			if r.Blocked {
				tone = toneAlert
			}
			sec.lines = append(sec.lines, line{text: secretroute.Format(r), tone: tone})
		}
		return withMethodNotes(sec, part.Routes)
	}
	rows := approvalRouteCells(part.Routes)
	protocols := []string{"HTTP", "GraphQL", "MCP", "HTTP body", "WebSocket messages"}
	for start := 0; start < len(rows); {
		end := start + 1
		for end < len(rows) && rows[end].protocol == rows[start].protocol && rows[end].host == rows[start].host {
			end++
		}
		group := rows[start:end]
		protocol := group[0].protocol
		if len(sec.lines) > 0 {
			sec.lines = append(sec.lines, line{})
		}
		sec.lines = append(sec.lines, line{text: protocols[protocol] + " " + group[0].host, tone: toneAccent})

		showMethod := protocol == 0 || protocol == 3 || protocol == 4 || slices.ContainsFunc(group, func(r approvalRouteRow) bool { return r.method != "*" })
		showEffect := slices.ContainsFunc(group, func(r approvalRouteRow) bool { return r.blocked })
		headers := []string{}
		if showEffect {
			headers = append(headers, "ACCESS")
		}
		if showMethod {
			headers = append(headers, "METHOD")
		}
		headers = append(headers, "PATH")
		switch protocol {
		case 1:
			headers = append(headers, "OPERATION", "FIELDS")
		case 2:
			headers = append(headers, "TOOLS")
		case 3:
			headers = append(headers, "BODY PLACES")
		case 4:
			headers = append(headers, "MESSAGE PLACE")
		}
		table := [][]string{headers}
		for _, row := range group {
			cells := []string{}
			if showEffect {
				effect := "ALLOW"
				if row.blocked {
					effect = "DENY"
				}
				cells = append(cells, effect)
			}
			if showMethod {
				cells = append(cells, row.method)
			}
			cells = append(cells, row.path)
			switch protocol {
			case 1:
				cells = append(cells, row.operation, row.names)
			case 2, 3:
				cells = append(cells, row.names)
			case 4:
				cells = append(cells, row.operation)
			}
			table = append(table, cells)
		}
		widths := make([]int, len(headers))
		for _, cells := range table {
			for i, cell := range cells {
				widths[i] = max(widths[i], len(cell))
			}
		}
		for i, cells := range table {
			var text strings.Builder
			text.WriteString("  ")
			for col, cell := range cells {
				if col == len(cells)-1 {
					text.WriteString(cell)
				} else {
					fmt.Fprintf(&text, "%-*s  ", widths[col], cell)
				}
			}
			tone := toneAccent
			if i == 0 {
				tone = toneDim
			} else if group[i-1].blocked {
				tone = toneAlert
			}
			sec.lines = append(sec.lines, line{text: text.String(), tone: tone})
		}
		start = end
	}
	return withMethodNotes(sec, part.Routes)
}

// withMethodNotes adds, under a section's routes, a note for each method
// they name that the HTTP Method Registry does not: the person approving is
// told a route naming it matches only requests using it, and may still
// approve it (ADR 26-12-02-140 §3). An agent's request names such a route
// without being warned, so this is where a typo in one is seen. A note names
// the methods, never the route again, and says each set once, so the routes
// above stay drawn once however many there are.
func withMethodNotes(sec section, routes []secretroute.Route) section {
	var said []string
	for _, r := range routes {
		warning := secretroute.MethodWarning(r)
		if warning == "" || slices.Contains(said, warning) {
			continue
		}
		if len(said) == 0 && len(sec.lines) > 0 {
			sec.lines = append(sec.lines, line{})
		}
		said = append(said, warning)
		sec.lines = append(sec.lines, line{text: warning, tone: toneWarn})
	}
	return sec
}

// Bound output before forming a Cartesian product. A small request may name
// thousands of hosts and paths, or repeat a long protocol constraint per row.
// The compact fallback renders each original route exactly once.
func approvalTableFits(routes []secretroute.Route) bool {
	const maxRows = 2048
	const maxBytes = 256 << 10
	rowsLeft, bytesLeft := maxRows, maxBytes
	var hostWidth, pathWidth, methodWidth, nameWidth, operationWidth int
	longest := func(values []string) int {
		n := 0
		for _, s := range values {
			n = max(n, len(s))
		}
		return n
	}
	joined := func(values []string) int {
		n := len(values)
		for _, s := range values {
			n += len(s)
		}
		return n
	}
	for _, r := range routes {
		hosts, paths, operations := len(r.Hosts), max(len(r.Paths), 1), 1
		names, operationBytes := 0, 0
		if r.GraphQL != nil {
			operations = max(len(r.GraphQL.Operations), 1)
			names = joined(r.GraphQL.Fields)
			operationBytes = longest(r.GraphQL.Operations)
		}
		if r.MCP != nil {
			names += joined(r.MCP.Tools)
		}
		if r.Body != nil {
			names += joined(r.Body.Places)
		}
		if r.WebSocket != nil {
			operations = len(r.WebSocket.Places)
			for _, place := range r.WebSocket.Places {
				operationBytes = max(operationBytes, len(place.Describe()))
			}
		}
		count := hosts
		if count > rowsLeft/paths {
			return false
		}
		count *= paths
		if count > rowsLeft/operations {
			return false
		}
		count *= operations
		hostWidth = max(hostWidth, longest(r.Hosts))
		pathWidth = max(pathWidth, longest(r.Paths))
		methodWidth = max(methodWidth, joined(r.Methods))
		nameWidth = max(nameWidth, names)
		operationWidth = max(operationWidth, operationBytes)
		width := longest(r.Hosts) + longest(r.Paths) + joined(r.Methods) + names + operationBytes + 64
		if count > bytesLeft/max(width, 1) {
			return false
		}
		rowsLeft -= count
		bytesLeft -= count * width
	}
	return (maxRows - rowsLeft) <= maxBytes/max(hostWidth+pathWidth+methodWidth+nameWidth+operationWidth+64, 1)
}
