package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// refRow is one entity as it was at an instant. Doc is the document as pitJSON
// spells it, Modified and Transition its last update, and Meta the rest of its
// metadata as pitMeta spells it.
type refRow struct {
	ID         string
	Version    int64
	State      string
	Doc        string
	Modified   time.Time // in UTC, so that == compares instants
	Transition string
	Meta       string
}

// pitRow is the row of an entity with metadata m and document doc.
func pitRow(m spi.EntityMeta, doc []byte) refRow {
	return refRow{ID: m.ID, Version: m.Version, State: m.State, Doc: pitJSON(doc),
		Modified: m.LastModifiedDate.UTC(), Transition: m.TransitionForLatestSave, Meta: pitMeta(m)}
}

func (r refRow) String() string {
	return fmt.Sprintf("%s v%d %s %s [modified %s by %q, %s]", r.ID, r.Version, r.State, r.Doc,
		r.Modified.Format(time.RFC3339Nano), r.Transition, r.Meta)
}

// pitMeta spells the metadata refRow has no field for.
func pitMeta(m spi.EntityMeta) string {
	return fmt.Sprintf("of tenant %s, model %s/%s, created %s, %s, user %q %q, executor %q %q, tx %q",
		m.TenantID, m.ModelRef.EntityName, m.ModelRef.ModelVersion, m.CreationDate.UTC().Format(time.RFC3339Nano), m.ChangeType,
		m.ChangeUser, m.ChangeUserKind, m.ChangeExecutor.ID, m.ChangeExecutor.Kind, m.TransactionID)
}

// pitJSON spells a document with its keys sorted and no spaces, so that equal
// documents are equal text. Text that is not JSON stays as it is.
func pitJSON(doc []byte) string {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return string(doc)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return string(doc)
	}
	return string(out)
}

// referenceAt answers "the entities of model at the instant" from
// entity_versions alone: per entity the highest version with
// valid_time <= at, unless it is a deletion. A version's last-modified date is
// its transaction_time. The rows are in byte order of the entity id.
func referenceAt(t *testing.T, pool *pgxpool.Pool, tenant spi.TenantID, model spi.ModelRef, at time.Time) []refRow {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT entity_id, version, state, doc::text, tenant_id, model_name, model_version, creation_date, transaction_time, transition,
		        change_type, change_user, change_user_kind, change_executor_id, change_executor_kind, transaction_id
		   FROM (SELECT DISTINCT ON (entity_id) *
		           FROM entity_versions
		          WHERE tenant_id = $1 AND model_name = $2 AND model_version = $3 AND valid_time <= $4
		          ORDER BY entity_id, version DESC) v
		  WHERE change_type <> 'DELETED'
		  ORDER BY entity_id COLLATE "C"`,
		string(tenant), model.EntityName, model.ModelVersion, at)
	if err != nil {
		t.Fatalf("reference: %v", err)
	}
	defer rows.Close()
	var out []refRow
	for rows.Next() {
		var doc []byte
		var m spi.EntityMeta
		if err := rows.Scan(&m.ID, &m.Version, &m.State, &doc, &m.TenantID, &m.ModelRef.EntityName,
			&m.ModelRef.ModelVersion, &m.CreationDate, &m.LastModifiedDate, &m.TransitionForLatestSave, &m.ChangeType, &m.ChangeUser, &m.ChangeUserKind,
			&m.ChangeExecutor.ID, &m.ChangeExecutor.Kind, &m.TransactionID); err != nil {
			t.Fatalf("reference: scan: %v", err)
		}
		out = append(out, pitRow(m, doc))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reference: %v", err)
	}
	return out
}

// pitHistory is a written history and the instants to read it at. Seed is the
// seed it was generated from.
type pitHistory struct {
	Tenants  []spi.TenantID
	Models   []spi.ModelRef
	Instants []time.Time
	Seed     uint64
}

const (
	pitEntities = 15 // per tenant and model
	pitOps      = 5  // per entity, on average
)

var pitStates = []string{"NEW", "OPEN", "DONE"}

// pitDoc is the document the histories write. Opt is absent in a third of
// them; N and S take few values, so that sorts have ties and groups members.
type pitDoc struct {
	N   int     `json:"n"`
	S   string  `json:"s"`
	Opt *string `json:"opt,omitempty"`
}

// pitWriter writes one tenant's entities and knows which of them exist, to
// choose between creating, updating and deleting.
type pitWriter struct {
	t      *testing.T
	rng    *rand.Rand
	ctx    context.Context
	store  spi.EntityStore
	tm     spi.TransactionManager
	ids    []string
	models map[string]spi.ModelRef
	live   map[string]bool
}

// randomHistory writes a random history through the store: two tenants that
// use the same entity ids, three models of which two differ only in name and
// two only in version, entities created, updated, deleted and created again,
// alone and up to four to a transaction, some of them twice in it, and
// transactions that roll back to a savepoint and write on. The ids mix upper
// and lower case, so byte order is not the order of a language. The instants
// are every version's, one microsecond before each, and one hour before and
// after them all.
func randomHistory(t *testing.T, f *postgres.StoreFactory, pool *pgxpool.Pool, seed uint64) pitHistory {
	t.Helper()
	t.Logf("history seed %d", seed)
	h := pitHistory{
		Tenants: []spi.TenantID{"pit-a", "pit-b"},
		Models: []spi.ModelRef{
			{EntityName: "pit-one", ModelVersion: "1"},
			{EntityName: "pit-two", ModelVersion: "1"},
			{EntityName: "pit-one", ModelVersion: "2"},
		},
		Seed: seed,
	}
	rng := rand.New(rand.NewPCG(seed, seed))
	writers := make([]*pitWriter, len(h.Tenants))
	for i, tenant := range h.Tenants {
		writers[i] = newPITWriter(t, f, rng, tenant, h.Models)
	}
	for left := len(writers) * len(h.Models) * pitEntities * pitOps; left > 0; {
		w := writers[rng.IntN(len(writers))]
		switch rng.IntN(5) {
		case 0, 1:
			left -= w.alone()
		case 2, 3:
			left -= w.together()
		case 4:
			left -= w.withSavepoint()
		}
	}
	h.Instants = pitInstants(t, pool)
	return h
}

func newPITWriter(t *testing.T, f *postgres.StoreFactory, rng *rand.Rand, tenant spi.TenantID, models []spi.ModelRef) *pitWriter {
	t.Helper()
	ctx := ctxWithTenant(tenant)
	store, err := f.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}
	tm, err := f.TransactionManager(ctx)
	if err != nil {
		t.Fatalf("TransactionManager: %v", err)
	}
	w := &pitWriter{t: t, rng: rng, ctx: ctx, store: store, tm: tm,
		models: map[string]spi.ModelRef{}, live: map[string]bool{}}
	for m, model := range models {
		spitest.EnsureLockedModel(t, f, ctx, model)
		for i := range pitEntities {
			first := 'a' + rune(i)
			if i%2 == 1 {
				first = 'A' + rune(i)
			}
			id := fmt.Sprintf("%c-%d", first, m)
			w.ids = append(w.ids, id)
			w.models[id] = model
		}
	}
	return w
}

// pick returns n different entities in random order.
func (w *pitWriter) pick(n int) []string {
	ids := make([]string, 0, n)
	for _, i := range w.rng.Perm(len(w.ids))[:n] {
		ids = append(ids, w.ids[i])
	}
	return ids
}

// write saves the entity, or, where it exists, deletes it one time in three.
func (w *pitWriter) write(ctx context.Context, id string) {
	w.t.Helper()
	if w.live[id] && w.rng.IntN(3) == 0 {
		if err := w.store.Delete(ctx, id); err != nil {
			w.t.Fatalf("delete %s: %v", id, err)
		}
		w.live[id] = false
		return
	}
	doc := pitDoc{N: 10 * w.rng.IntN(10), S: []string{"ant", "Bee", "cat", "Dog"}[w.rng.IntN(4)]}
	if w.rng.IntN(3) > 0 {
		opt := fmt.Sprintf("opt%d", w.rng.IntN(10))
		doc.Opt = &opt
	}
	data, err := json.Marshal(doc)
	if err != nil {
		w.t.Fatalf("marshal document: %v", err)
	}
	kinds := []spi.PrincipalKind{spi.PrincipalUser, spi.PrincipalService, spi.PrincipalSystem}
	pitSave(w.t, ctx, w.store, spi.EntityMeta{
		ID: id, ModelRef: w.models[id], State: pitStates[w.rng.IntN(len(pitStates))],
		TransitionForLatestSave: fmt.Sprintf("transition-%d", w.rng.IntN(10)),
		ChangeUser:              fmt.Sprintf("user-%d", w.rng.IntN(10)),
		ChangeUserKind:          kinds[w.rng.IntN(len(kinds))],
		ChangeExecutor: spi.Principal{
			ID: fmt.Sprintf("executor-%d", w.rng.IntN(10)), Kind: kinds[w.rng.IntN(len(kinds))],
		},
	}, string(data))
	w.live[id] = true
}

func pitSave(t *testing.T, ctx context.Context, store spi.EntityStore, meta spi.EntityMeta, doc string) {
	t.Helper()
	if _, err := store.Save(ctx, &spi.Entity{Meta: meta, Data: []byte(doc)}); err != nil {
		t.Fatalf("save %s: %v", meta.ID, err)
	}
}

// alone writes one entity outside a transaction. Like together and
// withSavepoint it returns the number of versions written.
func (w *pitWriter) alone() int {
	w.write(w.ctx, w.pick(1)[0])
	return 1
}

// together writes one to four entities in one transaction, and one in two of
// them again: the transaction stores one version, the second write's.
func (w *pitWriter) together() int {
	ids := w.pick(1 + w.rng.IntN(4))
	w.inTx(func(ctx context.Context, _ string) {
		for _, id := range ids {
			w.write(ctx, id)
			if w.rng.IntN(2) == 0 {
				w.write(ctx, id)
			}
		}
	})
	return len(ids)
}

// withSavepoint writes the first of three entities, then takes a savepoint,
// writes the first two, rolls back to it, and writes the second or the third.
func (w *pitWriter) withSavepoint() int {
	ids := w.pick(3)
	w.inTx(func(ctx context.Context, txID string) {
		w.write(ctx, ids[0])
		sp, err := w.tm.Savepoint(ctx, txID)
		if err != nil {
			w.t.Fatalf("savepoint: %v", err)
		}
		before := []bool{w.live[ids[0]], w.live[ids[1]]}
		w.write(ctx, ids[0])
		w.write(ctx, ids[1])
		if err := w.tm.RollbackToSavepoint(ctx, txID, sp); err != nil {
			w.t.Fatalf("roll back to savepoint: %v", err)
		}
		w.live[ids[0]], w.live[ids[1]] = before[0], before[1]
		w.write(ctx, ids[1+w.rng.IntN(2)])
	})
	return 2
}

func (w *pitWriter) inTx(fn func(ctx context.Context, txID string)) {
	w.t.Helper()
	txID, ctx, err := w.tm.Begin(w.ctx)
	if err != nil {
		w.t.Fatalf("begin: %v", err)
	}
	fn(ctx, txID)
	if err := w.tm.Commit(ctx, txID); err != nil {
		w.t.Fatalf("commit: %v", err)
	}
}

// pitInstants returns every distinct valid_time, each minus one microsecond,
// and one hour before the first and after the last.
func pitInstants(t *testing.T, pool *pgxpool.Pool) []time.Time {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT DISTINCT valid_time FROM entity_versions ORDER BY valid_time`)
	if err != nil {
		t.Fatalf("read instants: %v", err)
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var at time.Time
		if err := rows.Scan(&at); err != nil {
			t.Fatalf("scan instant: %v", err)
		}
		if len(out) == 0 {
			out = append(out, at.Add(-time.Hour))
		}
		out = append(out, at.Add(-time.Microsecond), at)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read instants: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("the history is empty")
	}
	return append(out, out[len(out)-1].Add(time.Hour))
}

// pitDocOf parses a row's document for the expectations computed in Go.
func pitDocOf(r refRow) pitDoc {
	var d pitDoc
	if err := json.Unmarshal([]byte(r.Doc), &d); err != nil {
		panic(fmt.Sprintf("document of %s: %v", r, err))
	}
	return d
}

// pitOptMatches is what the filter with a residual tests on opt.
func pitOptMatches(d pitDoc) bool { return d.Opt != nil && strings.ContainsAny(*d.Opt, "02468") }
