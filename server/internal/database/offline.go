package database

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/discobox-ai/x/gormdb"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// SQLiteFile resolves the file opened by the normal SQLite DSN. An external
// database or a memory database cannot be removed by uninstall.
func SQLiteFile(driver gormdb.Driver, dsn string) (string, error) {
	if driver != gormdb.DriverSQLite {
		return "", errors.New("the server uses an external database")
	}
	path, query, _ := strings.Cut(strings.TrimPrefix(gormdb.CleanDSN(dsn), "file:"), "?")
	params, err := url.ParseQuery(query)
	if err != nil || params.Get("mode") == "memory" || params.Has("vfs") ||
		strings.Contains(path, "#") || strings.HasPrefix(path, "//") || path == "" || path == ":memory:" {
		return "", errors.New("the server does not use a removable SQLite file")
	}
	path, err = url.PathUnescape(path)
	if err != nil {
		return "", errors.New("invalid SQLite filename")
	}
	// SQLite traverses symlinks before resolving "..", whereas filepath.Abs
	// cleans them lexically. Refuse ambiguous paths rather than opening a
	// different database from the serving process.
	if slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
		return "", errors.New("the SQLite filename contains a parent-directory component")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// OpenSQLiteReadOnly opens an existing database without creating it, applying
// migrations, or taking out a write connection.
func OpenSQLiteReadOnly(path string) (*gorm.DB, error) {
	name := url.URL{Path: filepath.ToSlash(path)}
	dsn := "file:" + name.EscapedPath() + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: newSQLLogger(os.Stderr, slowSQL),
	})
	if err != nil {
		return nil, fmt.Errorf("open SQLite read-only: %w", err)
	}
	return db, nil
}
