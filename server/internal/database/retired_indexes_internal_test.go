package database

import (
	"slices"
	"testing"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// A retired name the models declared again would be made by AutoMigrate and
// dropped by dropRetiredIndexes on every start, so the index meant by it
// would never exist.
func TestNoModelDeclaresARetiredIndex(t *testing.T) {
	db, err := gorm.Open(nil, &gorm.Config{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range model.AllModels() {
		stmt := &gorm.Statement{DB: db}
		if err := stmt.Parse(m); err != nil {
			t.Fatalf("parse %T: %v", m, err)
		}
		for _, index := range stmt.Schema.ParseIndexes() {
			if slices.Contains(retiredIndexes, index.Name) {
				t.Errorf("%s declares retired index %s", stmt.Schema.Table, index.Name)
			}
		}
	}
}
