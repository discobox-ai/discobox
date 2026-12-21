package database

import (
	"errors"

	"gorm.io/gorm"
)

// aroundStatements registers callbacks around every statement db runs: start
// before GORM's first callback and stop after its last, so what they time
// includes a wait for the connection and the transaction GORM wraps a write
// in. Each is made for one of GORM's operation types: create, query, update,
// delete, row or raw. name prefixes the callbacks' names, which GORM keeps
// unique.
func aroundStatements(db *gorm.DB, name string, start, stop func(operation string) func(*gorm.DB)) error {
	startName, stopName := name+"_start", name+"_stop"
	callbacks := db.Callback()
	return errors.Join(
		callbacks.Create().Before("*").Register(startName, start("create")),
		callbacks.Create().After("*").Register(stopName, stop("create")),
		callbacks.Query().Before("*").Register(startName, start("query")),
		callbacks.Query().After("*").Register(stopName, stop("query")),
		callbacks.Update().Before("*").Register(startName, start("update")),
		callbacks.Update().After("*").Register(stopName, stop("update")),
		callbacks.Delete().Before("*").Register(startName, start("delete")),
		callbacks.Delete().After("*").Register(stopName, stop("delete")),
		callbacks.Row().Before("*").Register(startName, start("row")),
		callbacks.Row().After("*").Register(stopName, stop("row")),
		callbacks.Raw().Before("*").Register(startName, start("raw")),
		callbacks.Raw().After("*").Register(stopName, stop("raw")),
	)
}
