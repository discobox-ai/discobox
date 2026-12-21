package database

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/x/gormdb"
)

// The binding history only grows, so a start on a database whose routes are
// already converted must not read all of it looking for retired ones.
func TestMigrateDoesNotRescanConvertedBindingEvents(t *testing.T) {
	db := newRouteScanDB(t)
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	if err := db.Write.Create(&model.SecretBindingEvent{ID: "bev-1", ProjectID: "project-1", BindingID: "bind-1",
		SecretID: "sec-1", Event: model.SecretBindingEventCreated, Actor: "user-1"}).Error; err != nil {
		t.Fatal(err)
	}

	var scans []string
	if err := db.Write.Callback().Query().After("gorm:query").Register("test:route_scans", func(tx *gorm.DB) {
		if sql := tx.Statement.SQL.String(); strings.Contains(sql, "secret_binding_events") && strings.Contains(sql, "LIKE") {
			scans = append(scans, sql)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if len(scans) != 0 {
		t.Errorf("a start on a converted database scanned secret_binding_events %d time(s), want 0: %s", len(scans), scans[0])
	}
}

// A column, or a place in a column, listed in routeTables after a database was
// upgraded is still converted on that database.
func TestMigrateConvertsRoutesListedAfterTheUpgrade(t *testing.T) {
	const legacy = `{"id":"bind-0","routes":[{"host":"api.github.com"}],"receipt":{"routeLists":[[{"host":"api.github.com"}]]}}`
	for name, earlier := range map[string][]routeColumn{
		"column": {{column: "binding", places: bindingRoutes}},
		"place":  {{column: "binding", places: bindingRoutes}, {column: "replaced", places: routeObjects}},
	} {
		t.Run(name, func(t *testing.T) {
			db := newRouteScanDB(t)
			listed := routeTables
			t.Cleanup(func() { routeTables = listed })
			routeTables = slices.Clone(listed)
			i := slices.IndexFunc(routeTables, func(table routeTable) bool { return table.table == "secret_binding_events" })
			routeTables[i].columns = earlier
			if err := db.Migrate(t.Context()); err != nil {
				t.Fatalf("first migrate: %v", err)
			}
			if err := db.Write.Create(&model.SecretBindingEvent{ID: "bev-1", ProjectID: "project-1", BindingID: "bind-1",
				SecretID: "sec-1", Event: model.SecretBindingEventRebound, Actor: "user-1"}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Write.Exec(`UPDATE secret_binding_events SET replaced = ? WHERE id = 'bev-1'`, legacy).Error; err != nil {
				t.Fatal(err)
			}

			routeTables = listed
			if err := db.Migrate(t.Context()); err != nil {
				t.Fatalf("second migrate: %v", err)
			}
			var replaced string
			if err := db.Write.Raw(`SELECT replaced FROM secret_binding_events WHERE id = 'bev-1'`).Scan(&replaced).Error; err != nil {
				t.Fatal(err)
			}
			if strings.Contains(replaced, `"host"`) {
				t.Errorf("replaced still holds a legacy route: %s", replaced)
			}
		})
	}
}

func newRouteScanDB(t *testing.T) *DB {
	t.Helper()
	db, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// A retired member listed in retiredRouteMembers after a database was upgraded
// is looked for on that database too: the stamp names what was scanned for.
func TestMigrateLooksForRetiredMembersListedAfterTheUpgrade(t *testing.T) {
	const legacy = `{"id":"bind-0","use":true,"routes":[{"hosts":["api.github.com"],"use":"reads"}]}`
	db := newRouteScanDB(t)
	listed := retiredRouteMembers
	t.Cleanup(func() { retiredRouteMembers = listed })
	retiredRouteMembers = slices.DeleteFunc(slices.Clone(listed), func(member string) bool { return member == `"use":"` })
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	if err := db.Write.Create(&model.SecretBindingEvent{ID: "bev-1", ProjectID: "project-1", BindingID: "bind-1",
		SecretID: "sec-1", Event: model.SecretBindingEventCreated, Actor: "user-1"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Exec(`UPDATE secret_binding_events SET binding = ? WHERE id = 'bev-1'`, legacy).Error; err != nil {
		t.Fatal(err)
	}

	retiredRouteMembers = listed
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	var binding string
	if err := db.Write.Raw(`SELECT binding FROM secret_binding_events WHERE id = 'bev-1'`).Scan(&binding).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(binding, `"use":"reads"`) {
		t.Errorf("binding still holds a judged route: %s", binding)
	}
}

// routeColumnStamp copies each routePlace field by field. A field added to
// routePlace changes where the scan finds routes, so it has to be in the stamp
// too, or a database stamped before it would never be scanned for it.
func TestRouteColumnStampCoversRoutePlace(t *testing.T) {
	var fields []string
	for field := range reflect.TypeFor[routePlace]().Fields() {
		fields = append(fields, field.Name)
	}
	if want := []string{"lists", "path"}; !slices.Equal(fields, want) {
		t.Errorf("routePlace has fields %v, but routeColumnStamp stamps only %v: add the new ones to the stamp, then here", fields, want)
	}
}
