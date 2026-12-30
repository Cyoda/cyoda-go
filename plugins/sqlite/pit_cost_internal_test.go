package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"

	spi "github.com/cyoda/cyoda-go-spi"
)

// costModel fills f with one model of tenant t: live entities, each with
// versions versions, the first at instant 1,000 and the last before 2,000;
// dead entities, created and deleted before instant 1,000; and later
// entities, created after instant 3,000.
func costModel(t *testing.T, f *StoreFactory, live, versions, dead, later int) {
	t.Helper()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(q, args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	add := func(class string, n, versions, from, step int, deleted bool) {
		t.Helper()
		if n == 0 {
			return
		}
		// The ids of the classes are mixed in entity-id order.
		exec(`WITH RECURSIVE i(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM i WHERE i < ?1-1),
		        v(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM v WHERE v < ?2)
		      INSERT INTO entity_versions (tenant_id, entity_id, model_name, model_version, version, change_type,
		          state, transition, transaction_id, change_user_kind, change_executor_id, change_executor_kind,
		          created_at, submit_time, data)
		      SELECT 't', printf('%08x-%s', (i*2654435761) & 4294967295, ?3), 'm', '1', v,
		             CASE WHEN ?6 AND v = ?2 THEN 'DELETED' ELSE 'UPDATED' END, 's' || (i%3), '', '', '', '', '',
		             ?4, ?4 + (v-1)*?5, CASE WHEN ?6 AND v = ?2 THEN NULL ELSE jsonb('{"n":' || i || '}') END
		      FROM i, v`, n, versions, class, from, step, deleted)
	}
	add("live", live, versions, 1000, 900/versions, false)
	add("dead", dead, 2, 100, 100, true)
	add("later", later, 1, 3001, 1, false)
	exec(`INSERT INTO entities (tenant_id, entity_id, model_name, model_version, version, deleted, state, transition,
	          change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id,
	          created_at, updated_at, data)
	      SELECT tenant_id, entity_id, model_name, model_version, version, change_type = 'DELETED', state, '',
	             change_type, '', '', '', '', '', created_at, MAX(submit_time), COALESCE(data, jsonb('{}'))
	      FROM entity_versions GROUP BY entity_id`)
}

// vmSteps runs the statement to its end and returns the number of steps
// SQLite's virtual machine took, a measure of its work that no load on the
// machine changes, and the number of rows.
func vmSteps(t *testing.T, f *StoreFactory, query string, args []any) (steps, rows int) {
	t.Helper()
	conn, err := f.db.Conn(context.Background())
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	defer conn.Close()
	if err := conn.Raw(func(dc any) error {
		stmt, _, err := dc.(driver.Conn).Raw().Prepare(query)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i, a := range args {
			switch v := a.(type) {
			case string:
				err = stmt.BindText(i+1, v)
			case int64:
				err = stmt.BindInt64(i+1, v)
			case int:
				err = stmt.BindInt(i+1, v)
			case float64:
				err = stmt.BindFloat(i+1, v)
			default:
				t.Fatalf("argument %d is a %T", i+1, a)
			}
			if err != nil {
				return err
			}
		}
		for stmt.Step() {
			rows++
		}
		steps = stmt.Status(sqlite3.STMTSTATUS_VM_STEP, false)
		return stmt.Err()
	}); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	return steps, rows
}

// TestSnapshotReads_CostFollowsTheLiveEntities: the work of a model-wide read
// at an instant, or at a transaction's snapshot, follows the entities live at
// that instant. More versions of them, and more entities deleted before it,
// leave it as it is; an entity created after it costs a small part of a live
// one. A page costs its own rows and an index entry for each entity it passes
// over.
func TestSnapshotReads_CostFollowsTheLiveEntities(t *testing.T) {
	const live = 200
	opts := spi.SearchOptions{ModelName: "m", ModelVersion: "1"}
	byN := []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric}}
	type statement struct {
		name  string
		query string
		args  []any
		rows  int
	}
	statements := func(s *entityStore, at int64) []statement {
		t.Helper()
		var out []statement
		rowsOf := func(name string, filter spi.Filter, order []spi.OrderSpec) {
			t.Helper()
			plan, err := planFor(filter)
			if err != nil {
				t.Fatalf("planFor: %v", err)
			}
			q, args, err := s.snapshotRowsQuery(opts, at, plan, order, -1)
			if err != nil {
				t.Fatalf("snapshotRowsQuery: %v", err)
			}
			out = append(out, statement{name, q, args, live})
		}
		rowsOf("rows", spi.Filter{}, nil)
		rowsOf("rows sorted by data", spi.Filter{}, byN)
		rowsOf("rows by a data condition", spi.Filter{Op: spi.FilterGte, Source: spi.SourceData, Path: "n",
			Value: json.Number("0"), Declared: []spi.DataType{spi.Integer}}, nil)
		updated := spi.Filter{Op: spi.FilterGte, Source: spi.SourceMeta, Path: "lastUpdateTime",
			Value: "1970-01-01T00:00:00Z", Declared: []spi.DataType{spi.ZonedDateTime}}
		byUpdated := []spi.OrderSpec{{Path: "lastUpdateTime", Source: spi.SourceMeta, Kind: spi.OrderTemporal}}
		rowsOf("rows by last update time", updated, byN)
		rowsOf("rows sorted by last update time", spi.Filter{}, byUpdated)
		q, args := s.snapshotIDStateQuery(opts, at)
		out = append(out, statement{"ids and states", q, args, live})
		q, args = s.snapshotCountByStateQuery(opts, at)
		out = append(out, statement{"count by state", q, args, 3})
		return append(out,
			statement{"page", getPageAsAtQuery, []any{"t", "m", "1", at, 20, 0}, 20},
			statement{"walk", getPageAsAtQuery, []any{"t", "m", "1", at, -1, 0}, live})
	}
	// cost is the steps of each statement on a model of the given shape.
	cost := func(t *testing.T, at int64, versions, dead, later int) map[string]int {
		t.Helper()
		f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "cost.db"))
		if err != nil {
			t.Fatalf("NewStoreFactoryForTest: %v", err)
		}
		defer f.Close()
		costModel(t, f, live, versions, dead, later)
		s := &entityStore{db: f.db, readDB: f.readDB, tenantID: "t", tm: f.tm, cfg: f.cfg}
		out := map[string]int{}
		for _, st := range statements(s, at) {
			steps, rows := vmSteps(t, f, st.query, st.args)
			if rows != st.rows {
				t.Fatalf("%s at %d: %d rows, want %d", st.name, at, rows, st.rows)
			}
			out[st.name] = steps
		}
		return out
	}
	for _, at := range []struct {
		name   string
		micros int64
	}{{"after the last change", 2500}, {"between the changes", 1400}} {
		t.Run(at.name, func(t *testing.T) {
			small := cost(t, at.micros, 3, 0, 0)
			versions := cost(t, at.micros, 60, 0, 0)
			dead := cost(t, at.micros, 3, 20*live, 0)
			later := cost(t, at.micros, 3, 0, 20*live)
			for name, base := range small {
				t.Logf("%-26s %7d; 20x versions %7d; 20x dead %7d; 20x later %7d", name, base, versions[name], dead[name], later[name])
				if versions[name] > base*11/10 {
					t.Errorf("%s: %d steps with 3 versions per entity, %d with 60", name, base, versions[name])
				}
				if name == "page" || name == "walk" {
					// An index entry for each of the entities passed over.
					for _, got := range []int{dead[name], later[name]} {
						if limit := base*11/10 + 20*live*15; got > limit {
							t.Errorf("%s: %d steps, %d with %d entities to pass over; want at most %d", name, base, got, 20*live, limit)
						}
					}
					continue
				}
				if dead[name] > base*11/10 {
					t.Errorf("%s: %d steps without dead entities, %d with %d", name, base, dead[name], 20*live)
				}
				// An index entry per later entity.
				if limit := base*11/10 + 20*live*12; later[name] > limit {
					t.Errorf("%s: %d steps without later entities, %d with %d; want at most %d", name, base, later[name], 20*live, limit)
				}
			}
		})
	}
}

// TestCurrentReads_IgnoreDeletedEntities: at the current state a condition or
// sort on the last update or creation time does not read the deleted entities through an
// index that holds them.
func TestCurrentReads_IgnoreDeletedEntities(t *testing.T) {
	const live = 200
	opts := spi.SearchOptions{ModelName: "m", ModelVersion: "1"}
	before2100 := func(path string) spi.Filter {
		return spi.Filter{Op: spi.FilterLt, Source: spi.SourceMeta, Path: path,
			Value: "2100-01-01T00:00:00Z", Declared: []spi.DataType{spi.ZonedDateTime}}
	}
	by := func(path string) []spi.OrderSpec {
		return []spi.OrderSpec{{Path: path, Source: spi.SourceMeta, Kind: spi.OrderTemporal}}
	}
	byN := []spi.OrderSpec{{Path: "n", Source: spi.SourceData, Kind: spi.OrderNumeric}}
	for _, analysed := range []bool{false, true} {
		cost := func(t *testing.T, dead int) map[string]int {
			t.Helper()
			f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "current.db"))
			if err != nil {
				t.Fatalf("NewStoreFactoryForTest: %v", err)
			}
			defer f.Close()
			costModel(t, f, live, 2, dead, 0)
			if analysed {
				if _, err := f.db.Exec("ANALYZE"); err != nil {
					t.Fatalf("ANALYZE: %v", err)
				}
			}
			s := &entityStore{db: f.db, readDB: f.readDB, tenantID: "t", tm: f.tm, cfg: f.cfg}
			out := map[string]int{}
			for _, c := range []struct {
				name   string
				filter spi.Filter
				order  []spi.OrderSpec
			}{
				{"last update time", before2100("lastUpdateTime"), byN},
				{"creation time", before2100("creationDate"), byN},
				{"sorted by last update time", spi.Filter{}, by("lastUpdateTime")},
				{"sorted by creation time", spi.Filter{}, by("creationDate")},
			} {
				plan, err := planFor(c.filter)
				if err != nil {
					t.Fatalf("planFor: %v", err)
				}
				q, args, err := s.currentRowsQuery(opts, plan, c.order, -1)
				if err != nil {
					t.Fatalf("currentRowsQuery: %v", err)
				}
				out[c.name], _ = vmSteps(t, f, q, args)
			}
			return out
		}
		t.Run(fmt.Sprintf("analysed=%v", analysed), func(t *testing.T) {
			without, with := cost(t, 0), cost(t, 20*live)
			for name, base := range without {
				if with[name] > base*11/10 {
					t.Errorf("%s: %d steps without deleted entities, %d with %d", name, base, with[name], 20*live)
				}
			}
		})
	}
}

// TestStateIndex_KeepsItsDateToItself: a condition on the state and the last
// update time, in entity-id order, does not search the state index by the
// date, for which SQLite would give up the order and read every match.
func TestStateIndex_KeepsItsDateToItself(t *testing.T) {
	f, err := NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("NewStoreFactoryForTest: %v", err)
	}
	defer f.Close()
	s := &entityStore{db: f.db, readDB: f.readDB, tenantID: "t", tm: f.tm, cfg: f.cfg}
	plan, err := planFor(spi.Filter{Op: spi.FilterAnd, Children: []spi.Filter{
		{Op: spi.FilterEq, Source: spi.SourceMeta, Path: "state", Value: "s1"},
		{Op: spi.FilterLt, Source: spi.SourceMeta, Path: "lastUpdateTime", Value: "2100-01-01T00:00:00Z", Declared: []spi.DataType{spi.ZonedDateTime}},
	}})
	if err != nil {
		t.Fatalf("planFor: %v", err)
	}
	q, args, err := s.currentRowsQuery(spi.SearchOptions{ModelName: "m", ModelVersion: "1"}, plan, nil, 51)
	if err != nil {
		t.Fatalf("currentRowsQuery: %v", err)
	}
	for _, r := range queryPlan(t, f.db, q, args) {
		if strings.Contains(r.detail, "updated_at") || strings.Contains(r.detail, "<expr>") {
			t.Errorf("the plan searches by the date: %s", r.detail)
		}
	}
}
