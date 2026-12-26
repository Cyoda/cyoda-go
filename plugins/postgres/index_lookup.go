package postgres

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// An expression an index on the entities table can serve reads the stored
// document column only when such an index exists; otherwise it reads the
// document decompressed once per row, as every other expression does. Read
// from the stored column, the expression detoasts the document again for every
// row it is tested on, which costs more than the one decompression on a scan
// that no index serves.
//
// Whether an index exists is read from the catalog, and the answer is kept by
// the store factory for indexLookupInterval (indexLookup). An index an
// operator creates or drops is therefore used, or no longer used, by the
// statements that start once the factory's answer is that old. A stale answer
// changes which of two copies of one document an expression reads, never the
// rows a statement returns.

// indexable is an expression an index on entities can serve: rendered over a
// document root, and as pg_get_indexdef prints the index column of that
// expression over the stored column doc.
type indexable struct {
	render func(root string) string
	// printed is the index column's expression as PostgreSQL prints it. A
	// top-level COLLATE is not part of it: CREATE INDEX makes it the column's
	// collation.
	printed string
	// collation is the collation the index column needs, "" for a type that
	// has none.
	collation string
	// sort is set for the key of a sort, whose direction is desc. A condition
	// is served in either direction.
	sort, desc bool
}

// indexColumn is a key column of an index on entities whose expression could
// serve an indexable one.
type indexColumn struct {
	printed, collation     string
	descending, nullsFirst bool
}

// indexColumns are the expression key columns of the indexes on entities.
type indexColumns []indexColumn

// serves reports whether a column of cs is e's expression, with its
// collation, and for a sort key in an order a scan of the index gives: every
// sort is NULLS LAST, which a forward scan of an index in the same direction
// with NULLS LAST gives, and a backward scan of one in the other direction
// with NULLS FIRST.
func (cs indexColumns) serves(e indexable) bool {
	for _, c := range cs {
		if c.printed != e.printed || c.collation != e.collation {
			continue
		}
		if !e.sort || (c.descending == e.desc) != c.nullsFirst {
			return true
		}
	}
	return false
}

// indexColumnsQuery lists the expression key columns of the indexes on the
// entities table the session resolves, as the statements do. An index counts
// when it is a valid, ready btree, the column has its type's default operator
// class, and it has no predicate or only NOT deleted, which every statement
// over the current state has. An index dropped after the statement's snapshot
// is still listed, but pg_get_indexdef no longer prints it, and it is left
// out. The statement takes no parameter and names no value from a request.
const indexColumnsQuery = `SELECT def.printed, COALESCE(co.collname, ''),
       (i.indoption[k.n - 1] & 1) <> 0, (i.indoption[k.n - 1] & 2) <> 0
  FROM pg_index i
  JOIN pg_class ic ON ic.oid = i.indexrelid
  JOIN pg_am am ON am.oid = ic.relam AND am.amname = 'btree'
  CROSS JOIN LATERAL generate_series(1, i.indnkeyatts) AS k(n)
  CROSS JOIN LATERAL pg_get_indexdef(i.indexrelid, k.n, false) AS def(printed)
  JOIN pg_opclass opc ON opc.oid = i.indclass[k.n - 1] AND opc.opcdefault
  LEFT JOIN pg_collation co ON co.oid = i.indcollation[k.n - 1]
 WHERE i.indrelid = 'entities'::regclass
   AND i.indisvalid AND i.indisready AND i.indislive
   AND i.indkey[k.n - 1] = 0
   AND def.printed IS NOT NULL
   AND (i.indpred IS NULL OR pg_get_expr(i.indpred, i.indrelid) = '(NOT deleted)')`

// indexLookupInterval is how long a factory uses an answer of the catalog
// before a statement reads it again.
const indexLookupInterval = 60 * time.Second

// indexLookup is a store factory's latest answer of indexColumnsQuery, which
// its entity stores share: every session of the factory resolves the same
// entities table, and the catalog holds no tenant's data.
//
// A statement that finds the answer younger than indexLookupInterval uses it.
// The first statement that finds it older reads the catalog and replaces it;
// a statement that finds another one reading uses the older answer meanwhile.
// None waits for the reader: a waiting statement can hold its transaction's
// connection, and the reader can need one from the same pool. Before there is
// an answer, each statement reads the catalog itself, as it has nothing else
// to use. A failed read fails the statement that made it and leaves the
// answer as it was.
type indexLookup struct {
	latest     atomic.Pointer[indexAnswer]
	refreshing atomic.Bool
}

// indexAnswer is an answer of indexColumnsQuery and when its read began.
type indexAnswer struct {
	cols indexColumns
	read time.Time
}

// columns is the factory's answer, read through q when it is absent or older
// than indexLookupInterval. q must read the catalog as it is when the
// statement starts (entityStore.currentRoot).
func (l *indexLookup) columns(ctx context.Context, q Querier) (indexColumns, error) {
	latest := l.latest.Load()
	if latest != nil {
		// realtime: the age of a catalog answer, which an operator's index changes in real time
		if time.Since(latest.read) < indexLookupInterval {
			return latest.cols, nil
		}
		if !l.refreshing.CompareAndSwap(false, true) {
			return latest.cols, nil
		}
		defer l.refreshing.Store(false)
	}
	// realtime: the age of a catalog answer, which an operator's index changes in real time
	read := time.Now()
	cols, err := indexColumnsOn(ctx, q)
	if err != nil {
		return nil, err
	}
	l.latest.Store(&indexAnswer{cols: cols, read: read})
	return cols, nil
}

// indexColumnsOn reads the expression key columns of the indexes on entities
// through q.
func indexColumnsOn(ctx context.Context, q Querier) (indexColumns, error) {
	rows, err := q.Query(ctx, indexColumnsQuery)
	if err != nil {
		return nil, fmt.Errorf("read the indexes on entities: %w", err)
	}
	defer rows.Close()
	var cs indexColumns
	for rows.Next() {
		var c indexColumn
		if err := rows.Scan(&c.printed, &c.collation, &c.descending, &c.nullsFirst); err != nil {
			return nil, fmt.Errorf("read the indexes on entities: %w", err)
		}
		cs = append(cs, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the indexes on entities: %w", err)
	}
	return cs, nil
}

// readsDataField reports whether a statement with filter and order has an
// expression over the data, the only kind an index on entities can serve.
func readsDataField(filter spi.Filter, order []spi.OrderSpec) bool {
	for _, o := range order {
		if o.Source != spi.SourceMeta {
			return true
		}
	}
	return filterReadsData(filter)
}

func filterReadsData(f spi.Filter) bool {
	if f.Path != "" && f.Source != spi.SourceMeta {
		return true
	}
	for _, c := range f.Children {
		if filterReadsData(c) {
			return true
		}
	}
	return false
}

// printedPath is the field at path in doc as pg_get_indexdef prints it: as
// jsonb, or with text set, as text. The path is one the renderer has already
// parsed (validateFilterPaths and validateOrderSpecs refuse any other at the
// search boundary), so it parses here.
func printedPath(path string, text bool) string {
	hops, _ := spi.ParseFilterPath(path)
	steps := pathAccessors(hops)
	e := "doc"
	for i, step := range steps {
		op := "->"
		if text && i == len(steps)-1 {
			op = "->>"
		}
		if strings.HasPrefix(step, "'") {
			step += "::text"
		}
		e = "(" + e + " " + op + " " + step + ")"
	}
	return e
}

// textAt is a text field under EQUALS, a range or STARTS_WITH:
// (doc->>'p') COLLATE "C".
func textAt(path string) indexable {
	return indexable{
		render:    func(root string) string { return "(" + jsonbExtractText(root, path) + `) COLLATE "C"` },
		printed:   "(" + printedPath(path, true) + ")",
		collation: "C",
	}
}

// numberAt is a number field compared with an operand:
// cyoda_jsonb_numeric(doc->'p').
func numberAt(path string) indexable {
	return indexable{
		render:  func(root string) string { return "cyoda_jsonb_numeric(" + jsonbExtractJSONB(root, path) + ")" },
		printed: "cyoda_jsonb_numeric(" + printedPath(path, false) + ")",
	}
}

// jsonbAt is a field as jsonb, which a boolean EQUALS compares: doc->'p'.
func jsonbAt(path string) indexable {
	return indexable{
		render:  func(root string) string { return jsonbExtractJSONB(root, path) },
		printed: "(" + printedPath(path, false) + ")",
	}
}

// dateKeyAt is the date key of a field as a value of t, under a condition or
// as a sort key: cyoda_date_key(doc->'p', 'T').
func dateKeyAt(path string, t spi.DataType) indexable {
	return indexable{
		render:  func(root string) string { return dateKeySQL(jsonbExtractJSONB(root, path), t) },
		printed: fmt.Sprintf("cyoda_date_key(%s, '%s'::text)", printedPath(path, false), t),
	}
}

// sortKeyAt is the key of a sort of class kind on a field, other than a date.
func sortKeyAt(path string, kind spi.OrderKind) indexable {
	switch kind {
	case spi.OrderNumeric:
		return indexable{
			render:  func(root string) string { return numberOrderSQL(jsonbExtractJSONB(root, path)) },
			printed: "cyoda_number_order(" + printedPath(path, false) + ")",
		}
	case spi.OrderBool:
		return indexable{
			render:  func(root string) string { return "cyoda_bool_key(" + jsonbExtractJSONB(root, path) + ")" },
			printed: "cyoda_bool_key(" + printedPath(path, false) + ")",
		}
	}
	return indexable{
		render:    func(root string) string { return "cyoda_string_key(" + jsonbExtractJSONB(root, path) + `) COLLATE "C"` },
		printed:   "cyoda_string_key(" + printedPath(path, false) + ")",
		collation: "C",
	}
}

// sorted is e as the key of a sort in the direction desc.
func (e indexable) sorted(desc bool) indexable {
	e.sort, e.desc = true, desc
	return e
}
