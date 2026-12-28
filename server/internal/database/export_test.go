package database

import "github.com/discobox-ai/discobox/server/internal/model"

// RetiredIndexes is retiredIndexes, for the external tests that put each back
// on an upgraded database.
var RetiredIndexes = retiredIndexes

// PostgresTarget is postgresTarget, for the external tests that run on a real
// PostgreSQL.
var PostgresTarget = postgresTarget

// ForgetRouteScans deletes every route column's stamp, for the external tests
// that write retired routes into a database a first Migrate already scanned:
// the next Migrate scans every column again, as it would on a database from
// before the upgrade, or one whose columns were listed since.
func (db *DB) ForgetRouteScans() error {
	return db.Write.Where("key LIKE ?", routeColumnStatePrefix+"%").Delete(&model.ServerState{}).Error
}

// IndexDefinition is indexDefinition, for the external tests that tell an
// index kept under a retired name from the one it replaced.
var IndexDefinition = indexDefinition
