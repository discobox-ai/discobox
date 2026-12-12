package database

// RetiredIndexes is retiredIndexes, for the external tests that put each back
// on an upgraded database.
var RetiredIndexes = retiredIndexes

// PostgresTarget is postgresTarget, for the external tests that run on a real
// PostgreSQL.
var PostgresTarget = postgresTarget

// IndexDefinition is indexDefinition, for the external tests that tell an
// index kept under a retired name from the one it replaced.
var IndexDefinition = indexDefinition
