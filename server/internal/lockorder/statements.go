package lockorder

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// Watch has db's statements noted on the transaction they run in. An UPDATE
// and a DELETE lock the rows they write, a SELECT with a locking clause those
// it reads, and an INSERT the parents its foreign keys name.
func Watch(db *gorm.DB) error {
	const name = "lockorder"
	callbacks := db.Callback()
	if callbacks.Query().Get(name) != nil {
		return nil
	}
	for _, register := range []func() error{
		func() error { return callbacks.Query().After("gorm:query").Register(name, afterQuery) },
		func() error { return callbacks.Create().After("gorm:create").Register(name, afterCreate) },
		func() error { return callbacks.Update().Before("gorm:update").Register(name+":rows", beforeWrite) },
		func() error { return callbacks.Update().After("gorm:update").Register(name, afterUpdate) },
		func() error { return callbacks.Delete().Before("gorm:delete").Register(name+":rows", beforeWrite) },
		func() error { return callbacks.Delete().After("gorm:delete").Register(name, afterDelete) },
		func() error { return callbacks.Raw().After("gorm:raw").Register(name, afterRaw) },
	} {
		if err := register(); err != nil {
			return err
		}
	}
	return nil
}

// followed is the transaction a statement's locks are noted on, or nil when
// there is none or the statement is marked Uncontended.
func followed(db *gorm.DB) *Tx {
	t := Of(db)
	if t == nil || db.DryRun || db.Error != nil {
		return nil
	}
	if skip, ok := db.Get(uncontendedKey); ok && skip == true {
		return nil
	}
	return t
}

// fail hands a test the mistake a statement made, at the statement.
func (t *Tx) fail(db *gorm.DB) {
	if t.err != nil {
		_ = db.AddError(t.err)
	}
}

func afterQuery(db *gorm.DB) {
	locking, ok := db.Statement.Clauses["FOR"].Expression.(clause.Locking)
	if !ok {
		return
	}
	t := followed(db)
	if t == nil {
		return
	}
	stmt := db.Statement
	strength, how := parseStrength(locking.Strength), "SELECT FOR "+strings.ToUpper(locking.Strength)
	asked, named := whereKeys(stmt)
	got, read := resultKeys(stmt)
	if !read && named && len(asked) == 1 && db.RowsAffected == 1 {
		got, read = asked, true
	}
	if !read && db.RowsAffected > 0 {
		t.report(fmt.Sprintf("%s on %s reads no ID to know its rows by: select the primary key", how, stmt.Table), stmt.Table+how)
	}
	for _, key := range got {
		t.lock(stmt.Table, key, strength, how)
	}
	for _, key := range asked {
		if !slices.Contains(got, key) {
			note(t.absent, stmt.Table, key)
		}
	}
	t.fail(db)
}

func afterCreate(db *gorm.DB) {
	t := followed(db)
	stmt := db.Statement
	if t == nil || stmt.Schema == nil {
		return
	}
	conflict, upsert := stmt.Clauses["ON CONFLICT"].Expression.(clause.OnConflict)
	upsert = upsert && !conflict.DoNothing
	eachRow(stmt.ReflectValue, func(row reflect.Value) {
		for _, parent := range parents(stmt, row) {
			t.lock(parent.table, parent.key, KeyShare, "the foreign key check of an INSERT into "+stmt.Table)
		}
		key, ok := rowKey(stmt, row)
		switch {
		case !ok || (conflict.DoNothing && db.RowsAffected == 0):
		case upsert && !t.Absent(stmt.Table, key):
			// It may have found the row standing, and locked it.
			t.lock(stmt.Table, key, NoKeyUpdate, "INSERT ON CONFLICT")
		default:
			// An upsert of a row the transaction looked for and did not find
			// inserts it, under the lock that keeps another from adding it.
			t.insert(stmt.Table, key)
		}
	})
	t.fail(db)
}

// writtenKey is where beforeWrite leaves the rows a write is about to lock.
const writtenKey = "lockorder:rows"

// beforeWrite finds the rows an UPDATE or a DELETE will write, while its
// conditions still match them. A test asks the database, so every statement is
// checked row by row. A running server reads them from the conditions alone,
// and leaves a statement that names no row unchecked.
func beforeWrite(db *gorm.DB) {
	t := followed(db)
	if t == nil || db.Statement.Schema == nil {
		return
	}
	if Strict() {
		keys, err := queryKeys(db)
		if err != nil {
			_ = db.AddError(fmt.Errorf("lockorder: read the rows a write of %s locks: %w", db.Statement.Table, err))
			return
		}
		db.InstanceSet(writtenKey, keys)
		return
	}
	keys, _ := whereKeys(db.Statement)
	if key, ok := rowKey(db.Statement, db.Statement.ReflectValue); ok {
		keys = []string{key}
	}
	db.InstanceSet(writtenKey, keys)
}

func writes(db *gorm.DB) (*Tx, []string) {
	t := followed(db)
	if t == nil || db.RowsAffected == 0 {
		return nil, nil
	}
	rows, _ := db.InstanceGet(writtenKey)
	keys, _ := rows.([]string)
	return t, keys
}

func afterUpdate(db *gorm.DB) {
	t, keys := writes(db)
	if t == nil {
		return
	}
	table := db.Statement.Table
	t.several(table, keys, "UPDATE")
	for _, key := range keys {
		t.lock(table, key, NoKeyUpdate, "UPDATE")
		if t.written[table][key] && !t.inserted[table][key] {
			t.rewritten(db, key)
		}
		note(t.written, table, key)
	}
	t.fail(db)
}

func afterDelete(db *gorm.DB) {
	t, keys := writes(db)
	if t == nil {
		return
	}
	t.several(db.Statement.Table, keys, "DELETE")
	for _, key := range keys {
		t.lock(db.Statement.Table, key, Update, "DELETE")
	}
	t.fail(db)
}

// several reports a statement that locks more than one new row. It locks them
// in whatever order the database finds them.
func (t *Tx) several(table string, keys []string, how string) {
	if t.anyOrder[table] {
		return
	}
	fresh := 0
	for _, key := range keys {
		if !t.Holds(table, key, NoKeyUpdate) {
			fresh++
		}
	}
	if fresh > 1 {
		t.report(fmt.Sprintf("one %s locks %d rows of %s in no order: lock them in ID order first", how, fresh, table), table+how)
	}
}

// rewritten checks the second UPDATE of a row in one transaction, for which
// PostgreSQL checks the row's foreign keys again even though they are
// unchanged. Only a project matters here. A pool or a harness config is
// locked against the check only to delete it, which its sandboxes prevent, or
// by a rename, which has locked those sandboxes by then.
func (t *Tx) rewritten(db *gorm.DB, key string) {
	if !Strict() || len(t.held["projects"]) > 0 || len(t.inserted["projects"]) > 0 {
		return
	}
	for _, relation := range db.Statement.Schema.Relationships.BelongsTo {
		if relation.FieldSchema.Table == "projects" {
			t.report(fmt.Sprintf("a second UPDATE of %s %s checks its foreign key to projects: lock the project FOR KEY SHARE first, or make it one UPDATE",
				db.Statement.Table, key), db.Statement.Table)
		}
	}
}

var rawWrite = regexp.MustCompile("(?is)^\\s*(UPDATE|DELETE\\s+FROM|INSERT\\s+INTO)\\s+[\"`]?([a-z_]+)")

// afterRaw checks a write given as SQL, whose rows are not known, by its
// table's place alone.
func afterRaw(db *gorm.DB) {
	t := followed(db)
	if t == nil || db.RowsAffected == 0 {
		return
	}
	write := rawWrite.FindStringSubmatch(db.Statement.SQL.String())
	if write == nil {
		return
	}
	table := strings.ToLower(write[2])
	if len(t.held[table]) == 0 && len(t.inserted[table]) == 0 {
		t.place(table, "", "raw SQL")
	}
	t.fail(db)
}

// keySeparator joins the columns of a primary key that has several.
const keySeparator = "\x1f"

// Key names a row of a table whose primary key has several columns.
func Key(columns ...string) string { return strings.Join(columns, keySeparator) }

func eachRow(value reflect.Value, visit func(reflect.Value)) {
	value = reflect.Indirect(value)
	switch value.Kind() {
	case reflect.Slice, reflect.Array:
		for i := range value.Len() {
			visit(reflect.Indirect(value.Index(i)))
		}
	case reflect.Struct:
		visit(value)
	}
}

// rowKey is the primary key of a row of the statement's model, or false for a
// value that is none or has no key.
func rowKey(stmt *gorm.Statement, row reflect.Value) (string, bool) {
	row = reflect.Indirect(row)
	if !row.IsValid() || row.Kind() != reflect.Struct || row.Type() != stmt.Schema.ModelType || len(stmt.Schema.PrimaryFields) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(stmt.Schema.PrimaryFields))
	for _, field := range stmt.Schema.PrimaryFields {
		value, zero := field.ValueOf(stmt.Context, row)
		if zero {
			return "", false
		}
		parts = append(parts, fmt.Sprint(value))
	}
	return Key(parts...), true
}

// resultKeys is the primary keys of the rows a query read, and whether its
// result carries them.
func resultKeys(stmt *gorm.Statement) ([]string, bool) {
	if stmt.Schema == nil {
		return nil, false
	}
	if columns, ok := stmt.Clauses["SELECT"].Expression.(clause.Select); ok && len(stmt.Schema.PrimaryFields) == 1 &&
		len(columns.Columns) == 1 && columns.Columns[0].Name == stmt.Schema.PrimaryFields[0].DBName {
		if ids, ok := stmt.Dest.(*[]string); ok {
			return slices.Clone(*ids), true
		}
	}
	var keys []string
	complete := true
	eachRow(stmt.ReflectValue, func(row reflect.Value) {
		key, ok := rowKey(stmt, row)
		if ok {
			keys = append(keys, key)
		}
		complete = complete && ok
	})
	return keys, complete && len(keys) > 0
}

type parent struct{ table, key string }

// parents is the rows a row's foreign keys name, in the order of their tables.
func parents(stmt *gorm.Statement, row reflect.Value) []parent {
	var out []parent
	for _, relation := range stmt.Schema.Relationships.BelongsTo {
		if relation.Field.TagSettings["CONSTRAINT"] == "-" || len(relation.References) != 1 {
			continue
		}
		value, zero := relation.References[0].ForeignKey.ValueOf(stmt.Context, row)
		if zero {
			continue
		}
		out = append(out, parent{table: relation.FieldSchema.Table, key: fmt.Sprint(reflect.Indirect(reflect.ValueOf(value)))})
	}
	slices.SortFunc(out, func(a, b parent) int {
		if ranks[a.table] != ranks[b.table] {
			return ranks[a.table] - ranks[b.table]
		}
		return strings.Compare(a.key, b.key)
	})
	return out
}

// whereKeys is the IDs a statement's conditions name, for a table whose
// primary key is one column. It answers false when they name none, or when an
// OR at their top level means others may match as well.
func whereKeys(stmt *gorm.Statement) ([]string, bool) {
	where, ok := stmt.Clauses["WHERE"].Expression.(clause.Where)
	if !ok || stmt.Schema == nil || len(stmt.Schema.PrimaryFields) != 1 {
		return nil, false
	}
	column := stmt.Schema.PrimaryFields[0].DBName
	return conditionKeys(where.Exprs, stmt.Table, column)
}

func conditionKeys(exprs []clause.Expression, table, column string) ([]string, bool) {
	for _, expr := range exprs {
		if _, or := expr.(clause.OrConditions); or {
			return nil, false
		}
	}
	isID := func(name any) bool {
		switch name := name.(type) {
		case string:
			return name == column || name == table+"."+column
		case clause.Column:
			return name.Name == column || name.Name == clause.PrimaryKey
		}
		return false
	}
	for _, expr := range exprs {
		switch expr := expr.(type) {
		case clause.Eq:
			if isID(expr.Column) {
				return stringValues(expr.Value)
			}
		case clause.IN:
			if isID(expr.Column) {
				return stringValues(expr.Values)
			}
		case clause.AndConditions:
			if keys, ok := conditionKeys(expr.Exprs, table, column); ok {
				return keys, true
			}
		case clause.Expr:
			if keys, ok := sqlKeys(expr, table, column); ok {
				return keys, true
			}
		}
	}
	return nil, false
}

var sqlCondition = regexp.MustCompile(`(?i)(?:^|[\s(])((?:[a-z_]+\.)?[a-z_]+)\s*(?:=|\bIN\b)\s*\(?\s*\?`)

func sqlKeys(expr clause.Expr, table, column string) ([]string, bool) {
	if strings.Contains(strings.ToUpper(expr.SQL), " OR ") {
		return nil, false
	}
	for _, match := range sqlCondition.FindAllStringSubmatchIndex(expr.SQL, -1) {
		name := expr.SQL[match[2]:match[3]]
		if name != column && name != table+"."+column {
			continue
		}
		if at := strings.Count(expr.SQL[:match[1]-1], "?"); at < len(expr.Vars) {
			return stringValues(expr.Vars[at])
		}
	}
	return nil, false
}

func stringValues(value any) ([]string, bool) {
	switch value := value.(type) {
	case string:
		return []string{value}, true
	case []string:
		return slices.Clone(value), true
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			out = append(out, fmt.Sprint(item))
		}
		return out, true
	case int, int64:
		return []string{fmt.Sprint(value)}, true
	}
	return nil, false
}

// queryKeys reads the primary keys a write's conditions match now. It goes to
// the connection itself, so that the read is no statement to anything that
// counts or times them.
func queryKeys(db *gorm.DB) (_ []string, err error) {
	stmt := db.Statement
	session := db.Session(&gorm.Session{NewDB: true, DryRun: true})
	read := session.Table(stmt.Table).Statement
	columns := make([]clause.Column, 0, len(stmt.Schema.PrimaryFields))
	for _, field := range stmt.Schema.PrimaryFields {
		columns = append(columns, clause.Column{Name: field.DBName})
	}
	read.Schema = stmt.Schema
	read.AddClause(clause.Select{Columns: columns})
	read.AddClause(clause.From{})
	if where, ok := stmt.Clauses["WHERE"].Expression.(clause.Where); ok {
		read.AddClause(clause.Where{Exprs: slices.Clone(where.Exprs)})
	}
	// GORM adds the key of the value written as it builds the statement.
	for _, value := range []reflect.Value{stmt.ReflectValue, reflect.ValueOf(stmt.Model)} {
		_, ids := schema.GetIdentityFieldValuesMap(stmt.Context, reflect.Indirect(value), stmt.Schema.PrimaryFields)
		if column, values := schema.ToQueryValues(stmt.Table, stmt.Schema.PrimaryFieldDBNames, ids); len(values) > 0 {
			read.AddClause(clause.Where{Exprs: []clause.Expression{clause.IN{Column: column, Values: values}}})
			break
		}
	}
	read.Build("SELECT", "FROM", "WHERE")
	rows, err := stmt.ConnPool.QueryContext(stmt.Context, read.SQL.String(), read.Vars...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closed := rows.Close(); err == nil {
			err = closed
		}
	}()
	var keys []string
	for rows.Next() {
		parts := make([]string, len(columns))
		into := make([]any, len(columns))
		for i := range parts {
			into[i] = &parts[i]
		}
		if err := rows.Scan(into...); err != nil {
			return nil, err
		}
		keys = append(keys, Key(parts...))
	}
	slices.Sort(keys)
	return keys, rows.Err()
}
