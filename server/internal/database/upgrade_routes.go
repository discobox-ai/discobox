package database

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/hostscope"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// legacyRoute is a route as it was stored before routes named host patterns
// (ADR 26-10-27-880 §8): a host covering itself and every host beneath it,
// or `*`, and a path prefix on whole segments. Only the upgrade reads it: the
// grant retirement, which runs over a database of that era, and
// upgradeRouteShapes, which converts what is left of it.
type legacyRoute struct {
	Host    string `json:"host"`
	Path    string `json:"path,omitempty"`
	Blocked bool   `json:"blocked,omitempty"`
}

// decodeLegacyRoutes reads a stored route list of the legacy shape. A route
// already in the new shape is an error, never read as one naming no host: a
// step that reads legacy routes runs before upgradeRouteShapes converts them.
func decodeLegacyRoutes(text string) ([]legacyRoute, error) {
	if text = strings.TrimSpace(text); text == "" || text == "null" {
		return nil, nil
	}
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		return nil, err
	}
	for _, route := range raw {
		if _, ok := route["hosts"]; ok {
			return nil, fmt.Errorf("route list %s is already in the shape routes have now", text)
		}
	}
	var routes []legacyRoute
	if err := json.Unmarshal([]byte(text), &routes); err != nil {
		return nil, err
	}
	return routes, nil
}

// normalizeLegacyRoute is the reading every legacy route was written through
// (secretroute.Normalize as it was): the host normalized as hostscope does,
// not empty, and a host name or `*`; the path from "/", without a trailing
// "/", and "/" alone no path.
func normalizeLegacyRoute(route legacyRoute) (legacyRoute, error) {
	host := hostscope.Normalize(route.Host)
	switch {
	case host == "":
		return legacyRoute{}, fmt.Errorf("a route must name a host")
	case host != secretroute.AnyHost && (strings.ContainsAny(host, "/?#@:= \t*") || hasControlRune(host)):
		return legacyRoute{}, fmt.Errorf("route host %q is not a host name", host)
	}
	routePath := strings.TrimSpace(route.Path)
	if routePath != "" {
		if !strings.HasPrefix(routePath, "/") {
			return legacyRoute{}, fmt.Errorf("route path %q must start with /", routePath)
		}
		if strings.ContainsAny(routePath, "?# \t") || hasControlRune(routePath) {
			return legacyRoute{}, fmt.Errorf("route path %q must be a plain path", routePath)
		}
		routePath = strings.TrimRight(routePath, "/")
		if strings.Contains(routePath, "//") {
			return legacyRoute{}, fmt.Errorf("route path %q has an empty segment", routePath)
		}
		for _, segment := range strings.Split(routePath, "/") {
			if segment == "." || segment == ".." {
				return legacyRoute{}, fmt.Errorf("route path %q has a %q segment", routePath, segment)
			}
		}
	}
	return legacyRoute{Host: host, Path: routePath, Blocked: route.Blocked}, nil
}

func hasControlRune(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) })
}

// upgradeLegacyRoutes is a route list in the shape routes have now: its
// legacy routes read by the one rule the pool reads its own old routes by
// (secretroute.FromLegacyList), beside the routes current already holds in
// the new shape. It widens nothing: a list it cannot convert, or one it
// empties, refuses every request rather than reading as no routes. Each route
// not converted exactly is logged with what the list belongs to.
func upgradeLegacyRoutes(what string, routes []legacyRoute, current []model.SecretRoute) []model.SecretRoute {
	legacy := make([]secretroute.LegacyRoute, 0, len(routes))
	for _, route := range routes {
		legacy = append(legacy, secretroute.LegacyRoute{Host: route.Host, Path: route.Path, Blocked: route.Blocked})
	}
	converted, notes := secretroute.FromLegacyList(legacy, current)
	for _, note := range notes {
		log.Printf("the routes of %s: %s (ADR 26-10-27-880 §8)", what, note)
	}
	return converted
}

// upgradeRouteList converts one stored route list to the shape routes have
// now, and reports whether it changed. A list whose every route is in the new
// shape is left as it is, so the step is idempotent; in a list holding any
// legacy route the legacy routes are converted (upgradeLegacyRoutes) and each
// new one kept. A legacy route that still carries a use is blocked, as every
// reader of one reads it (ADR 26-10-27-880 §8).
func upgradeRouteList(what string, raw json.RawMessage) (json.RawMessage, bool, error) {
	if text := strings.TrimSpace(string(raw)); text == "" || text == "null" {
		return raw, false, nil
	}
	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil {
		return nil, false, err
	}
	var legacy []legacyRoute
	var current []model.SecretRoute
	changed := false
	for _, element := range elements {
		clean, retired, stripped, err := secretroute.StripRetiredPolicy(element)
		if err != nil {
			return nil, false, err
		}
		if retired {
			log.Printf("the routes of %s now refuse every request because the list contained a blocked or judged route", what)
			encoded, err := json.Marshal(secretroute.RefusingList())
			return encoded, true, err
		}
		var shape struct {
			Hosts []string `json:"hosts"`
		}
		if err := json.Unmarshal(clean, &shape); err != nil {
			return nil, false, err
		}
		if shape.Hosts == nil {
			var old legacyRoute
			if err := json.Unmarshal(clean, &old); err != nil {
				return nil, false, err
			}
			legacy = append(legacy, old)
			changed = true
			continue
		}
		var route model.SecretRoute
		if err := json.Unmarshal(clean, &route); err != nil {
			return nil, false, err
		}
		current = append(current, route)
		changed = changed || stripped
	}
	if !changed {
		return raw, false, nil
	}
	if len(legacy) > 0 {
		current = upgradeLegacyRoutes(what, legacy, current)
	}
	encoded, err := json.Marshal(current)
	if err != nil {
		return nil, false, err
	}
	return encoded, true, nil
}

// upgradeRouteLists converts each required list independently.
func upgradeRouteLists(what string, raw json.RawMessage) (json.RawMessage, bool, error) {
	var lists []json.RawMessage
	if err := json.Unmarshal(raw, &lists); err != nil {
		return nil, false, err
	}
	changed := false
	for i, list := range lists {
		next, moved, err := upgradeRouteList(what, list)
		if err != nil {
			return nil, false, err
		}
		if moved {
			lists[i] = next
			changed = true
		}
	}
	if !changed {
		return raw, false, nil
	}
	next, err := json.Marshal(lists)
	return next, true, err
}

// upgradeNestedRoutes converts the route lists inside one stored JSON
// document: the "routes" member of every object path reaches. path names the
// members to descend through, each an object or a list of them.
func upgradeNestedRoutes(what string, raw json.RawMessage, path ...string) (json.RawMessage, bool, error) {
	text := bytes.TrimSpace(raw)
	if len(text) == 0 || string(text) == "null" {
		return raw, false, nil
	}
	if len(path) == 1 && path[0] == "#" {
		return upgradeRouteLists(what, text)
	}
	if text[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(text, &items); err != nil {
			return nil, false, err
		}
		changed := false
		for i, item := range items {
			next, itemChanged, err := upgradeNestedRoutes(what, item, path...)
			if err != nil {
				return nil, false, err
			}
			if itemChanged {
				items[i], changed = next, true
			}
		}
		if !changed {
			return raw, false, nil
		}
		encoded, err := json.Marshal(items)
		return encoded, true, err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(text, &object); err != nil {
		return nil, false, err
	}
	if len(path) == 1 && path[0] == "*" {
		changed := false
		for key, list := range object {
			next, moved, err := upgradeRouteList(what, list)
			if err != nil {
				return nil, false, err
			}
			if moved {
				object[key] = next
				changed = true
			}
		}
		if !changed {
			return raw, false, nil
		}
		next, err := json.Marshal(object)
		return next, true, err
	}
	key := "routes"
	if len(path) > 0 {
		key = path[0]
	}
	member, ok := object[key]
	if !ok {
		return raw, false, nil
	}
	var next json.RawMessage
	var changed bool
	var err error
	if len(path) > 0 {
		next, changed, err = upgradeNestedRoutes(what, member, path[1:]...)
	} else {
		next, changed, err = upgradeRouteList(what, member)
	}
	if err != nil || !changed {
		return raw, false, err
	}
	object[key] = next
	encoded, err := json.Marshal(object)
	return encoded, true, err
}

// routeColumn is one stored column holding routes: where in it they are, and
// which discoboxes' pools hold them, whose sentinel delivery is marked when
// they change.
type routeColumn struct {
	table, column string
	pending       bool // refuse affected pending approvals
	lists         bool // column holds independent route lists, rather than one list
	// path descends from the column's document to the objects whose "routes"
	// member is a route list; none is the column being the list.
	path []string

	holders func(tx *gorm.DB, id string) ([]sandboxRef, error)
}

// routeColumns are every stored column that holds routes.
var routeColumns = []routeColumn{
	{table: "secrets", column: "routes", holders: secretHolders},
	{table: "secrets", column: "route_constraints", lists: true, holders: secretHolders},
	{table: "secret_bindings", column: "routes", holders: bindingHolders},
	{table: "secret_requests", column: "routes", pending: true},
	{table: "secret_requests", column: "use_routes", pending: true},
	{table: "secret_requests", column: "delegate_routes", pending: true},
	{table: "secret_requests", column: "use_policies", path: []string{}, pending: true},
	{table: "secret_requests", column: "delegate_policies", path: []string{}, pending: true},
	{table: "secret_requests", column: "use_grant", path: []string{"routeLists"}},
	{table: "secret_requests", column: "delegate_grant", path: []string{"routeLists"}},
	// The snapshot each binding event keeps of its binding.
	{table: "secret_binding_events", column: "binding", path: []string{}},
	{table: "secret_bindings", column: "receipt", path: []string{"routeLists", "#"}},
	{table: "secret_binding_events", column: "binding", path: []string{"receipt", "routeLists", "#"}},
	// A rebound event's snapshot of the binding it replaced.
	{table: "secret_binding_events", column: "replaced", path: []string{}},
	{table: "secret_binding_events", column: "replaced", path: []string{"receipt", "routeLists", "#"}},
	{table: "secret_requests", column: "use_receipt", path: []string{"routeLists", "#"}},
	{table: "secret_requests", column: "delegate_receipt", path: []string{"routeLists", "#"}},
	// The credentials a harness image declares, each with its routes.
	{table: "harness_configs", column: "secrets", path: []string{}},
	// The save-back providers a harness bundle declares, each with its
	// routes.
	{table: "harness_configs", column: "save_back", path: []string{"providers"}},
	{table: "harness_configs", column: "save_back", path: []string{"providers", "typeRoutes", "*"}},
}

// strictMethodsRedeliveredStateKey is the server_state row recording that
// every sentinel holder on a pool whose agent had not declared strict methods
// was marked once for allow-only routes (ADR 26-12-08-015): written in the
// transaction that marks them, so a start that fails before it commits marks
// them again, and one after never does.
const strictMethodsRedeliveredStateKey = "sentinel-strict-methods"

// routeScanBatch is how many rows of one column upgradeRouteColumn reads at
// once, so a large table (binding event history) is never held whole.
const routeScanBatch = 500

// upgradeRouteShapes converts every stored route of the legacy shape to the
// shape routes have now (ADR 26-10-27-880 §4, §8), without widening:
// secretroute.FromLegacy keeps what each covered — a host h becomes h and
// *.h, a path p becomes p/** — and a route it refuses is dropped when open
// and kept refusing at least what it did when blocked (upgradeLegacyRoutes).
// A list holding an active block or a retired judge reference becomes a
// refusal (ADR 26-12-08-015). It runs after the grant retirement, which reads
// the legacy shape, on every start, so a column listed in routeColumns later
// is reached on a database already upgraded; only rows holding a retired
// member are read (upgradeRouteColumn), and a row whose routes are all in the
// new shape is left alone, so after the first run it writes nothing. Each
// row converts in its own transaction, with the sentinel delivery of the
// discoboxes holding its routes marked, so their pools are sent the lists in
// the shape they are now held in.
func upgradeRouteShapes(db *gorm.DB) error {
	for _, column := range routeColumns {
		if err := upgradeRouteColumn(db, column); err != nil {
			return err
		}
	}
	return redeliverToLenientMethodAgents(db)
}

// redeliverToLenientMethodAgents marks, once, every sentinel holder on a pool
// whose agent has not declared strict methods, so an agent from before
// allow-only routes is sent its grants again with POST taken out of every
// route that names its methods (poolRouteLists): one that kept them would
// still read an unreadable POST body or a method override as allowed. A
// database new to this release marks nothing and records that it is done.
func redeliverToLenientMethodAgents(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var done model.ServerState
		err := tx.Where("key = ?", strictMethodsRedeliveredStateKey).First(&done).Error
		if err == nil {
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var holders []sandboxRef
		if err := tx.Table("sandbox_secrets").Select("DISTINCT sandbox_secrets.project_id, sandbox_secrets.sandbox_id AS id").
			Joins("JOIN sandboxes ON sandboxes.id = sandbox_secrets.sandbox_id").
			Joins("JOIN pools ON pools.id = sandboxes.pool_id").
			Where("pools.sentinel_strict_methods = ?", false).
			Scan(&holders).Error; err != nil {
			return err
		}
		if err := markDirty(tx, sentinelsResourceType, holders); err != nil {
			return err
		}
		return tx.Create(&model.ServerState{Key: strictMethodsRedeliveredStateKey, Value: model.RawJSON(`true`)}).Error
	})
}

// retiredRouteMembers are what upgradeRouteColumn looks for in a column, each
// lower-cased and matched anywhere in its text: only a legacy route has a
// "host" member, only a retired one "blocked", or a "use" or "useId" naming
// a judge rule; a list of new ones has none. A judge rule was named by a
// string, and a binding snapshot's own "use" is a bool, so the patterns take
// the string's opening quote: every binding event would match otherwise, and
// be read on every start. Every writer of these columns is encoding/json,
// which writes no space after the colon. No binding, binding snapshot,
// receipt or request part written now matches one
// (TestRetiredRouteMembersMatchNoCurrentDocument); a harness config's own
// "host" does, so its few rows are read on every start.
var retiredRouteMembers = []string{`"host"`, `"blocked"`, `"use":"`, `"useid":"`}

func upgradeRouteColumn(db *gorm.DB, column routeColumn) error {
	migrator := db.Migrator()
	if !migrator.HasTable(column.table) || !migrator.HasColumn(column.table, column.column) {
		return nil
	}
	clauses := make([]string, len(retiredRouteMembers))
	args := make([]any, len(retiredRouteMembers))
	for i, member := range retiredRouteMembers {
		clauses[i] = "LOWER(" + column.column + ") LIKE ?"
		args[i] = "%" + member + "%"
	}
	match := strings.Join(clauses, " OR ")
	after := ""
	for {
		var rows []map[string]any
		if err := db.Table(column.table).Select("id", column.column).
			Where("id > ?", after).Where(match, args...).
			Order("id").Limit(routeScanBatch).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			if err := upgradeRouteRow(db, column, columnText(row["id"]), json.RawMessage(columnText(row[column.column]))); err != nil {
				return err
			}
		}
		if len(rows) < routeScanBatch {
			return nil
		}
		after = columnText(rows[len(rows)-1]["id"])
	}
}

func upgradeRouteRow(db *gorm.DB, column routeColumn, id string, raw json.RawMessage) error {
	what := fmt.Sprintf("%s %s", strings.TrimSuffix(column.table, "s"), id)
	var next json.RawMessage
	var changed bool
	var err error
	if column.lists {
		next, changed, err = upgradeRouteLists(what, raw)
	} else if column.path == nil {
		next, changed, err = upgradeRouteList(what, raw)
	} else {
		next, changed, err = upgradeNestedRoutes(what, raw, column.path...)
	}
	if err != nil {
		// Left as it is: the strict route decoder refuses it wherever it is
		// read, so it grants nothing, and failing the start would serve
		// nothing that could repair or delete it (REVIEW.md).
		log.Printf("the routes of %s cannot be read, and are left as they are, granting nothing: %v", what, err)
		return nil
	}
	if !changed {
		return nil
	}
	log.Printf("converted the routes of %s to allow-only policy", what)
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Table(column.table).Where("id = ?", id).UpdateColumn(column.column, string(next)).Error; err != nil {
			return err
		}
		if column.pending && bytes.Contains(next, []byte(`"hosts":[]`)) {
			if err := tx.Table(column.table).Where("id = ? AND status = ?", id, model.SecretRequestStatusPending).Updates(map[string]any{
				"status":           model.SecretRequestStatusDenied,
				"message":          "A requested policy used retired credential routes. Submit a new request with allow-only routes.",
				"decided_at":       time.Now().UTC(),
				"decided_by":       model.SecretBindingActorSystem,
				"use_outcome":      gorm.Expr("CASE WHEN use_asked THEN ? ELSE '' END", model.SecretRequestPartDenied),
				"delegate_outcome": gorm.Expr("CASE WHEN delegate_asked THEN ? ELSE '' END", model.SecretRequestPartDenied),
			}).Error; err != nil {
				return err
			}
		}
		if column.holders == nil {
			return nil
		}
		held, err := column.holders(tx, id)
		if err != nil {
			return err
		}
		return markDirty(tx, sentinelsResourceType, held)
	})
}

// bindingHolders are the discoboxes holding a sentinel a binding delivers, or
// one handed on under it: the ones whose pool holds its routes.
func bindingHolders(db *gorm.DB, bindingID string) ([]sandboxRef, error) {
	var out []sandboxRef
	err := db.Table("sandbox_secrets").Select("DISTINCT project_id, sandbox_id AS id").
		Where("binding_id = ? OR binding_id IN (?)", bindingID, db.Table("secret_bindings").Select("id").Where("parent_id = ?", bindingID)).
		Scan(&out).Error
	return out, err
}
