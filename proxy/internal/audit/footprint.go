package audit

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	"gorm.io/gorm/schema"
)

// A row is charged to its client for the bytes it adds to the database file.
// The charge is computed from SQLite's file format
// (https://www.sqlite.org/fileformat2.html) and the row's own schema, so a
// column or an index added to a model is charged without a change here.
const (
	// pageBytes is SQLite's default page size, which gormdb leaves as it is.
	pageBytes = 4096
	// leafRoom is what a leaf page holds beside its header.
	leafRoom = pageBytes - 8
	// tableLocalMax and indexLocalMax are the most of a payload a table's and
	// an index's leaf page keeps. A longer payload keeps at least localMin
	// there and the rest on overflow pages of overflowRoom bytes each.
	tableLocalMax = pageBytes - 35
	indexLocalMax = (pageBytes-12)*64/255 - 23
	localMin      = (pageBytes-12)*32/255 - 23
	overflowRoom  = pageBytes - 4
	// rowIDBytes is the most a row ID takes, up to 2^42 rows.
	rowIDBytes = 6
	// pageExtra is what a leaf page costs beside its cells: its header, its
	// entry in a parent page that can be half empty, and its entry in the
	// pointer map that auto_vacuum keeps.
	pageExtra = 8 + 2*(rowIDBytes+6) + 5
	// timeBytes is the most a time takes: the driver stores one as text.
	timeBytes = 40
)

// footprint is what one row takes in the database file.
type footprint struct {
	// cell is the row's bytes on a leaf page of its table.
	cell int64
	// overflow is the pages the row fills beside that leaf page.
	overflow int64
	// index is the bytes of its index entries. An index takes its entries in
	// no order, so its pages can be half empty, and each entry counts twice.
	index int64
}

// ceiling is the most the row can add to the file wherever it is written. A
// row that does not fit the last leaf page opens a new one, and leaves less
// than its own size unused on the page before. It is also what a row
// rewritten later is charged: a row that grows can split its page in two.
func (f footprint) ceiling() int64 {
	return 2*f.cell + pageExtra + f.overflow*pageBytes + f.index
}

// leafTail is how full the last leaf page of a table is. A table's row IDs
// only grow, so every row is written there.
type leafTail struct{ used int64 }

// place adds a row to the table's last leaf page and returns what the row adds
// to the file: its own bytes, and, when it opens a page, what it left unused on
// the one before.
func (t *leafTail) place(f footprint) int64 {
	charge := f.cell + f.overflow*pageBytes + f.index
	if t.used+f.cell > leafRoom {
		charge += leafRoom - t.used + pageExtra
		t.used = 0
	}
	t.used += f.cell
	return charge
}

// tableShape is the columns of a model's table, and of each of its indexes.
type tableShape struct {
	columns []*schema.Field
	indexes [][]*schema.Field
}

var (
	shapesMu sync.RWMutex
	shapes   = map[reflect.Type]*tableShape{}
	// schemaCache is GORM's own cache of the schemas it parses.
	schemaCache sync.Map
)

// shapeOf reads a model's shape. It panics on a model GORM cannot parse, which
// AutoMigrate would have refused when the database was opened.
func shapeOf(model any) *tableShape {
	key := reflect.TypeOf(model)
	shapesMu.RLock()
	known, ok := shapes[key]
	shapesMu.RUnlock()
	if ok {
		return known
	}
	parsed, err := schema.Parse(model, &schemaCache, schema.NamingStrategy{})
	if err != nil {
		panic(fmt.Sprintf("audit: parse %T: %v", model, err))
	}
	shape := &tableShape{}
	for _, name := range parsed.DBNames {
		shape.columns = append(shape.columns, parsed.FieldsByDBName[name])
	}
	for _, index := range parsed.ParseIndexes() {
		var columns []*schema.Field
		for _, option := range index.Fields {
			columns = append(columns, option.Field)
		}
		shape.indexes = append(shape.indexes, columns)
	}
	shapesMu.Lock()
	shapes[key] = shape
	shapesMu.Unlock()
	return shape
}

// footprintOf measures model, a pointer to a row of a counted table.
func footprintOf(model any) footprint {
	shape := shapeOf(model)
	row := reflect.ValueOf(model).Elem()
	record := newRecordSize()
	for _, column := range shape.columns {
		switch {
		case column.PrimaryKey:
			// An integer primary key is the row ID. The record holds a NULL.
			record.add(1, 0)
		case column.Name == chargeColumn:
			// Not known until the row is measured.
			record.add(1, 8)
		default:
			record.addValue(column, row)
		}
	}
	var f footprint
	f.cell, f.overflow = cellBytes(record.bytes(), tableLocalMax)
	f.cell += rowIDBytes
	for _, columns := range shape.indexes {
		entry := newRecordSize()
		for _, column := range columns {
			entry.addValue(column, row)
		}
		entry.add(1, rowIDBytes)
		cell, overflow := cellBytes(entry.bytes(), indexLocalMax)
		f.index += 2*cell + overflow*pageBytes
	}
	return f
}

// chargeColumn is the field every counted model keeps its charge in.
const chargeColumn = "Charge"

// cellBytes is a payload's bytes on its leaf page, the page's pointer to it
// included, and the overflow pages it fills.
func cellBytes(payload, localMax int64) (cell, overflow int64) {
	local := payload
	if payload > localMax {
		local = localMin + (payload-localMin)%overflowRoom
		if local > localMax {
			local = localMin
		}
		overflow = (payload - local + overflowRoom - 1) / overflowRoom
		cell = 4
	}
	return cell + 2 + varintBytes(payload) + local, overflow
}

// recordSize adds up a record: a header of one type per value, and the values.
type recordSize struct{ header, body int64 }

func newRecordSize() *recordSize { return &recordSize{} }

func (r *recordSize) add(header, body int64) {
	r.header += header
	r.body += body
}

func (r *recordSize) addValue(column *schema.Field, row reflect.Value) {
	value, _ := column.ValueOf(context.Background(), row)
	if _, ok := value.(time.Time); ok {
		r.add(1, timeBytes)
		return
	}
	switch v := reflect.ValueOf(value); v.Kind() {
	case reflect.String:
		n := int64(v.Len())
		r.add(varintBytes(13+2*n), n)
	case reflect.Bool:
		r.add(1, 0)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		r.add(1, integerBytes(v.Int()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		r.add(1, integerBytes(int64(min(v.Uint(), 1<<62))))
	default:
		panic(fmt.Sprintf("audit: column %s is a %T, which has no measured size", column.DBName, value))
	}
}

func (r *recordSize) bytes() int64 {
	header := r.header + 1
	if header > 127 {
		header++
	}
	return header + r.body
}

// integerBytes is how many bytes SQLite stores an integer in.
func integerBytes(v int64) int64 {
	if v == 0 || v == 1 {
		return 0
	}
	if v < 0 {
		v = ^v
	}
	switch {
	case v < 1<<7:
		return 1
	case v < 1<<15:
		return 2
	case v < 1<<23:
		return 3
	case v < 1<<31:
		return 4
	case v < 1<<47:
		return 6
	default:
		return 8
	}
}

func varintBytes(v int64) int64 {
	n := int64(1)
	for v >>= 7; v > 0; v >>= 7 {
		n++
	}
	return min(n, 9)
}
