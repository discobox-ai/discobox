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
	"gorm.io/gorm/clause"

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

// routeTable is one table holding routes, in one or more of its columns. A
// scan reads the table once for its unstamped columns (routeColumnStamp), and
// converts each row's columns together, in one transaction. holders are the discoboxes whose pools hold a row's routes,
// whose sentinel delivery is marked when they change.
type routeTable struct {
	table   string
	columns []routeColumn
	holders func(tx *gorm.DB, id string) ([]sandboxRef, error)
}

// routeColumn is one column holding routes, and every place in its document
// they are.
type routeColumn struct {
	column  string
	pending bool // what a pending request asks for: one refusing refuses the request
	places  []routePlace
}

// routePlace is one place in a column's document holding routes.
type routePlace struct {
	lists bool // independent route lists, rather than one list
	// path descends from the column's document to the objects whose "routes"
	// member is a route list; none is the column being the list. "#" last
	// is a member holding route lists, "*" last an object whose every member
	// is a route list.
	path []string
}

// The places a column's document holds routes, by the document's shape.
var (
	routeList     = []routePlace{{}}
	routeLists    = []routePlace{{lists: true}}
	routeObjects  = []routePlace{{path: []string{}}}
	receiptRoutes = []routePlace{{path: []string{"routeLists", "#"}}}
	// A binding snapshot holds its routes and its receipt's route lists.
	bindingRoutes = []routePlace{{path: []string{}}, {path: []string{"receipt", "routeLists", "#"}}}
)

// routeTables are every stored column that holds routes.
var routeTables = []routeTable{
	{table: "secrets", holders: secretHolders, columns: []routeColumn{
		{column: "routes", places: routeList},
		{column: "route_constraints", places: routeLists},
	}},
	{table: "secret_bindings", holders: bindingHolders, columns: []routeColumn{
		{column: "routes", places: routeList},
		{column: "receipt", places: receiptRoutes},
	}},
	{table: "secret_requests", columns: []routeColumn{
		{column: "routes", pending: true, places: routeList},
		{column: "use_routes", pending: true, places: routeList},
		{column: "delegate_routes", pending: true, places: routeList},
		{column: "use_policies", pending: true, places: routeObjects},
		{column: "delegate_policies", pending: true, places: routeObjects},
		{column: "use_grant", places: []routePlace{{path: []string{"routeLists"}}}},
		{column: "delegate_grant", places: []routePlace{{path: []string{"routeLists"}}}},
		{column: "use_receipt", places: receiptRoutes},
		{column: "delegate_receipt", places: receiptRoutes},
	}},
	// The snapshot each binding event keeps of its binding, and a rebound
	// event's of the binding it replaced.
	{table: "secret_binding_events", columns: []routeColumn{
		{column: "binding", places: bindingRoutes},
		{column: "replaced", places: bindingRoutes},
	}},
	// The credentials a harness image declares, each with its routes, and the
	// providers a harness bundle declares, in harness.providers and in
	// save-back, each with its routes and its routes by credential type.
	{table: "harness_configs", columns: []routeColumn{
		{column: "secrets", places: routeObjects},
		{column: "save_back", places: []routePlace{{path: []string{"providers"}}, {path: []string{"providers", "typeRoutes", "*"}}}},
		{column: "providers", places: []routePlace{{path: []string{}}, {path: []string{"typeRoutes", "*"}}}},
	}},
}

// routeScanBatch is how many rows of one table upgradeRouteTable reads at
// once, so a large table (binding event history) is never held whole.
const routeScanBatch = 500

// upgradeRouteShapes converts every stored route of the legacy shape to the
// shape routes have now (ADR 26-10-27-880 §4, §8), without widening:
// secretroute.FromLegacy keeps what each covered — a host h becomes h and
// *.h, a path p becomes p/** — and a route it refuses is dropped when open
// and kept refusing at least what it did when blocked (upgradeLegacyRoutes).
// A list holding an active block or a retired judge reference becomes a
// refusal (ADR 26-12-08-015). It runs after the grant retirement, which reads
// the legacy shape. Each column is scanned until it is stamped with what it
// was scanned for (routeColumnStamp), so a column listed in routeTables later,
// or one given a new place or a new retired member, is reached on a database
// already upgraded, and a start on an upgraded database reads nothing: the
// binding history only grows (#2687). A table is read once for its unstamped
// columns, only its rows holding a retired member (upgradeRouteTable), and a
// row whose routes are all in the new shape is left alone. Each row converts
// in its own transaction, with the
// sentinel delivery of the discoboxes holding its routes marked, so their
// pools are sent the lists in the shape they are now held in.
func upgradeRouteShapes(db *gorm.DB) error {
	for _, table := range routeTables {
		if err := upgradeRouteTable(db, table); err != nil {
			return err
		}
	}
	return redeliverToLenientMethodAgents(db)
}

// strictMethodsRedeliveredStateKey is the server_state row recording that
// every sentinel holder on a pool whose agent had not declared strict methods
// was marked once for allow-only routes (ADR 26-12-08-015): written in the
// transaction that marks them, so a start that fails before it commits marks
// them again, and one after never does. Once is enough: an agent rolled back
// afterwards declares less, which sentinelShapeChanged resends for; a control
// plane rolled back onto the converted database is not a supported path
// (docs/agent-credentials-protocol.md).
const strictMethodsRedeliveredStateKey = "sentinel-strict-methods"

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

// retiredRouteMembers are what upgradeRouteTable looks for in a column,
// matched anywhere in its text: only a legacy route has a "host" member, only
// a retired one "blocked", or a "use" or "useId" naming a judge rule; a list
// of new ones has none. A judge rule was named by a string, and a binding
// snapshot's own "use" is a bool, so the patterns take the string's opening
// quote: every binding event would match otherwise, and be read by every
// scan. Every writer of these columns is encoding/json, which writes these
// keys in this case and no space after the colon, so each is matched as
// stored: PostgreSQL's LIKE is case-sensitive (SQLite's ignores ASCII case),
// so a pattern spelled otherwise ("useid") finds nothing there. No binding, binding
// snapshot, receipt or request part written now matches one
// (TestRetiredRouteMembersMatchNoCurrentDocument). A harness config's own
// "host" does match, so a scan reads its few rows. A stamped column is not
// scanned again (routeColumnStamp), so a document written in a retired shape
// after the stamp would stay unconverted.
var retiredRouteMembers = []string{`"host"`, `"blocked"`, `"use":"`, `"useId":"`}

// routeColumnStatePrefix begins the key of every server_state row stamping a
// route column as scanned (routeColumnStamp).
const routeColumnStatePrefix = "route-shapes:"

// routeColumnStateKey is the server_state row stamping one route column.
func routeColumnStateKey(table, column string) string {
	return routeColumnStatePrefix + table + "." + column
}

// routeConverterVersion is the version of what upgradeRouteColumn can
// convert, carried in every column's stamp. Raise it when the converter learns
// to convert a value it used to log and leave, so that a stamped column is
// scanned again and the value converted.
const routeConverterVersion = 1

// routeColumnStamp is what a column is stamped with once every row of it
// holding a retired member was converted: the places it was converted at, the
// members it was scanned for, and routeConverterVersion. A stamp that differs,
// or none, scans the column again, so a place, a pattern or a converter fix
// added later is reached on an upgraded database. Every field of routePlace is
// in the stamp, and TestRouteColumnStampCoversRoutePlace fails when one is
// added without it. Nothing the server writes now holds a retired member
// (TestRetiredRouteMembersMatchNoCurrentDocument), and every server that can
// run beside this one writes routes in the new shape: a rolling upgrade holds
// only between releases that lease, all of which write allow-only routes.
func routeColumnStamp(column routeColumn) (model.RawJSON, error) {
	type place struct {
		Lists bool     `json:"lists,omitempty"`
		Path  []string `json:"path"`
	}
	places := make([]place, 0, len(column.places))
	for _, p := range column.places {
		places = append(places, place{Lists: p.lists, Path: p.path})
	}
	stamp, err := json.Marshal(struct {
		Places    []place  `json:"places"`
		Members   []string `json:"members"`
		Converter int      `json:"converter"`
	}{places, retiredRouteMembers, routeConverterVersion})
	return model.RawJSON(stamp), err
}

// upgradeRouteTable converts the rows of table's unstamped columns that hold a
// retired member, then stamps those columns. A row it cannot read is logged
// and left, and its column stamped all the same: it is logged once, on the
// scan that found it, rather than bringing the scan back on every start.
func upgradeRouteTable(db *gorm.DB, table routeTable) error {
	migrator := db.Migrator()
	if !migrator.HasTable(table.table) {
		return nil
	}
	keys := make([]string, 0, len(table.columns))
	for _, column := range table.columns {
		keys = append(keys, routeColumnStateKey(table.table, column.column))
	}
	var states []model.ServerState
	if err := db.Where("key IN ?", keys).Find(&states).Error; err != nil {
		return err
	}
	stamped := make(map[string]string, len(states))
	for _, state := range states {
		stamped[state.Key] = string(state.Value)
	}
	var columns []routeColumn
	var stamps []model.ServerState
	selected := []string{"id"}
	var clauses []string
	var args []any
	for _, column := range table.columns {
		if held, err := hasColumn(db, table.table, column.column); err != nil {
			return err
		} else if !held {
			continue
		}
		stamp, err := routeColumnStamp(column)
		if err != nil {
			return err
		}
		key := routeColumnStateKey(table.table, column.column)
		if current, ok := stamped[key]; ok && current == string(stamp) {
			continue
		}
		stamps = append(stamps, model.ServerState{Key: key, Value: stamp})
		columns = append(columns, column)
		selected = append(selected, column.column)
		for _, member := range retiredRouteMembers {
			clauses = append(clauses, column.column+" LIKE ?")
			args = append(args, "%"+member+"%")
		}
	}
	if len(columns) == 0 {
		return nil
	}
	match := strings.Join(clauses, " OR ")
	after := ""
	for {
		var rows []map[string]any
		if err := db.Table(table.table).Select(selected).
			Where("id > ?", after).Where(match, args...).
			Order("id").Limit(routeScanBatch).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			if err := upgradeRouteRow(db, table, columns, row); err != nil {
				return err
			}
		}
		if len(rows) < routeScanBatch {
			return db.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "key"}},
				DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at"}),
			}).Create(&stamps).Error
		}
		after = columnText(rows[len(rows)-1]["id"])
	}
}

// upgradeRouteRow converts every route column of one row, and writes the ones
// that changed in one transaction.
func upgradeRouteRow(db *gorm.DB, table routeTable, columns []routeColumn, row map[string]any) error {
	id := columnText(row["id"])
	what := fmt.Sprintf("%s %s", strings.TrimSuffix(table.table, "s"), id)
	updates := map[string]any{}
	refused := false
	for _, column := range columns {
		raw := json.RawMessage(columnText(row[column.column]))
		next, changed, err := upgradeRouteColumn(what, raw, column.places)
		if err != nil {
			// Left as it is: the strict route decoder refuses it wherever it
			// is read, so it grants nothing, and failing the start would
			// serve nothing that could repair or delete it (REVIEW.md).
			log.Printf("the routes of %s (%s) cannot be read, and are left as they are, granting nothing: %v", what, column.column, err)
			continue
		}
		if !changed {
			continue
		}
		// The text it held, which nothing keeps once it is written over.
		// Routes hold no credential value.
		log.Printf("converted the routes of %s (%s) to allow-only policy; it was %s", what, column.column, raw)
		updates[column.column] = string(next)
		refused = refused || column.pending && bytes.Contains(next, []byte(`"hosts":[]`))
	}
	if len(updates) == 0 {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Table(table.table).Where("id = ?", id).UpdateColumns(updates).Error; err != nil {
			return err
		}
		if refused {
			denied := tx.Table(table.table).Where("id = ? AND status = ?", id, model.SecretRequestStatusPending).Updates(map[string]any{
				"status":           model.SecretRequestStatusDenied,
				"message":          "A requested policy used retired credential routes. Submit a new request with allow-only routes.",
				"decided_at":       time.Now().UTC(),
				"decided_by":       model.SecretBindingActorSystem,
				"use_outcome":      gorm.Expr("CASE WHEN use_asked THEN ? ELSE '' END", model.SecretRequestPartDenied),
				"delegate_outcome": gorm.Expr("CASE WHEN delegate_asked THEN ? ELSE '' END", model.SecretRequestPartDenied),
			})
			if denied.Error != nil {
				return denied.Error
			}
			// Every other answer wakes the requester's box in the answering
			// transaction: sandboxPower has no periodic scan, so a box that
			// powered down blocked on this request would stay down.
			if denied.RowsAffected > 0 {
				var asker sandboxRef
				if err := tx.Table(table.table).Select("project_id AS project_id, sandbox_id AS id").Where("id = ?", id).Take(&asker).Error; err != nil {
					return err
				}
				if asker.ID != "" {
					if err := markDirty(tx, sandboxPowerResourceType, []sandboxRef{asker}); err != nil {
						return err
					}
				}
			}
		}
		if table.holders == nil {
			return nil
		}
		held, err := table.holders(tx, id)
		if err != nil {
			return err
		}
		return markDirty(tx, sentinelsResourceType, held)
	})
}

// upgradeRouteColumn converts the routes at each of places in one column's
// document, in turn.
func upgradeRouteColumn(what string, raw json.RawMessage, places []routePlace) (json.RawMessage, bool, error) {
	// A row is read whole when any of its columns holds a retired member, so
	// its other columns may be NULL (a secret with no harness constraints):
	// nothing to convert, not something that cannot be read.
	if text := strings.TrimSpace(string(raw)); text == "" || text == "null" {
		return raw, false, nil
	}
	changed := false
	for _, place := range places {
		var next json.RawMessage
		var moved bool
		var err error
		switch {
		case place.lists:
			next, moved, err = upgradeRouteLists(what, raw)
		case place.path == nil:
			next, moved, err = upgradeRouteList(what, raw)
		default:
			next, moved, err = upgradeNestedRoutes(what, raw, place.path...)
		}
		if err != nil {
			return nil, false, err
		}
		if moved {
			raw, changed = next, true
		}
	}
	return raw, changed, nil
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
