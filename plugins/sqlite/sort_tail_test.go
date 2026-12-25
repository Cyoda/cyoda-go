package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// TestSortTail_OrdersAsTheKernel: the ORDER BY a data sort renders, the
// class's key and the cyoda_sort_tail term, orders stored documents exactly as
// spi.LessByOrder orders the entities, for every class, in both directions,
// with one key (the tail ends with the entity id) and with two (the first
// key's tail has no id, the second's has). The values hold own values that
// tie on the key, every stray kind, the edges of the number encoding, strings
// that are prefixes of one another or hold U+0000, composites, null and an
// absent field; the ids differ in length.
func TestSortTail_OrdersAsTheKernel(t *testing.T) {
	db := openPlannerDB(t).db
	ctx := context.Background()
	values := []string{"", "null", "5", "5.0", "-0", "0", "1e-400", "-1e-400", "1e400", "-1e400",
		"4.9e-324", "-4.9e-324", "1.7976931348623157e308", "-3", "3",
		`""`, `"a"`, `"ab"`, `"a\u0000"`, `"a\u0000b"`, `"a\u0001"`, `"\u0000"`, `"b"`, `"ÿ"`, `"😀"`,
		`"2024-01-01"`, `"2023-12-31"`, `"2024-01-01T00:00:00Z"`, `"2024-01-01T01:00:00+01:00"`, `"10:00"`, `"10:00:00"`,
		"true", "false", "{}", `{"x":1}`, "[]", "[5]"}
	seconds := []string{"", `"x"`, `"y"`, "5", "true"}
	ids := []string{"a", "b", "aa", "0", "Z", "a0", "550e8400-e29b-41d4-a716-446655440000"}

	type row struct {
		id  string
		doc string
	}
	var rows []row
	for i, v := range values {
		for j := range 3 {
			doc := ""
			if v != "" {
				doc = `"v":` + v
			}
			if w := seconds[(i+j)%len(seconds)]; w != "" {
				if doc != "" {
					doc += ","
				}
				doc += `"w":` + w
			}
			rows = append(rows, row{id: fmt.Sprintf("%s%d", ids[(i*3+j)%len(ids)], i*3+j), doc: "{" + doc + "}"})
		}
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE sorted (entity_id TEXT, data BLOB)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, r := range rows {
		if _, err := db.ExecContext(ctx, `INSERT INTO sorted VALUES (?, jsonb(?))`, r.id, r.doc); err != nil {
			t.Fatalf("store %s: %v", r.doc, err)
		}
	}
	entities := make(map[string]*spi.Entity, len(rows))
	for _, r := range rows {
		entities[r.id] = &spi.Entity{Meta: spi.EntityMeta{ID: r.id}, Data: []byte(r.doc)}
	}

	classes := []struct {
		name string
		kind spi.OrderKind
		typ  spi.DataType
	}{
		{"number", spi.OrderNumeric, 0}, {"text", spi.OrderText, 0}, {"boolean", spi.OrderBool, 0},
		{"local date", spi.OrderTemporal, spi.LocalDate}, {"zoned date-time", spi.OrderTemporal, spi.ZonedDateTime},
		{"local time", spi.OrderTemporal, spi.LocalTime},
	}
	for _, c := range classes {
		for _, desc := range []bool{false, true} {
			first := spi.OrderSpec{Source: spi.SourceData, Path: "v", Kind: c.kind, Type: c.typ, Desc: desc}
			for _, order := range [][]spi.OrderSpec{
				{first},
				{first, {Source: spi.SourceData, Path: "w", Kind: spi.OrderText, Desc: !desc}},
			} {
				t.Run(fmt.Sprintf("%s desc=%v keys=%d", c.name, desc, len(order)), func(t *testing.T) {
					keys, err := orderKeys(order, "")
					if err != nil {
						t.Fatalf("orderKeys: %v", err)
					}
					query := `SELECT entity_id FROM sorted` + orderByClause(keys)
					got := queryIDs(t, db, query)
					want := make([]string, 0, len(rows))
					for _, r := range rows {
						want = append(want, r.id)
					}
					slices.SortFunc(want, func(a, b string) int {
						switch {
						case spi.LessByOrder(entities[a], entities[b], order):
							return -1
						case spi.LessByOrder(entities[b], entities[a], order):
							return 1
						}
						return 0
					})
					if len(got) != len(want) {
						t.Fatalf("%s\nSQL gave %d rows, want %d", query, len(got), len(want))
					}
					if !slices.Equal(got, want) {
						for i := range got {
							if got[i] != want[i] {
								t.Fatalf("%s\nfirst difference at %d: SQL %s (%s), kernel %s (%s)",
									query, i, got[i], entities[got[i]].Data, want[i], entities[want[i]].Data)
							}
						}
					}
				})
			}
		}
	}
}

// queryIDs is the first column of every row query returns, in order.
func queryIDs(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return ids
}
