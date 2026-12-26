package parity

import (
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cyoda/cyoda-go/e2e/parity/client"
)

// sortSimpleWorkflowJSON is a minimal workflow for sort scenarios that do not
// need lifecycle state changes — just the automatic NONE→CREATED init transition.
// Scenarios that need the approve transition use searchWorkflowJSON from search.go.
const sortSimpleWorkflowJSON = `{
	"importMode": "REPLACE",
	"workflows": [{
		"version": "1.1", "name": "sort-wf", "initialState": "NONE", "active": true,
		"states": {
			"NONE": {"transitions": [{"name": "init", "next": "CREATED", "manual": false}]},
			"CREATED": {}
		}
	}]
}`

// sortMatchAll matches every entity (reused across sort parity scenarios).
const sortMatchAll = `{"type":"group","operator":"AND","conditions":[]}`

// setupSortModel imports the default sample document, locks the model, and
// attaches the simple sort workflow (NONE→CREATED, no manual transitions).
func setupSortModel(t *testing.T, c *client.Client, modelName string, modelVersion int) {
	t.Helper()
	setupModelWithWorkflow(t, c, modelName, modelVersion, wfBaseSample, sortSimpleWorkflowJSON)
}

// setupSortModelWithSample is like setupSortModel but accepts a custom sample
// document, which determines the model schema (field types, nested paths).
// Use this for scenarios that need non-default fields (boolean, score, etc.).
func setupSortModelWithSample(t *testing.T, c *client.Client, modelName string, modelVersion int, sampleDoc string) {
	t.Helper()
	if err := c.ImportModel(t, modelName, modelVersion, sampleDoc); err != nil {
		t.Fatalf("ImportModel: %v", err)
	}
	if err := c.LockModel(t, modelName, modelVersion); err != nil {
		t.Fatalf("LockModel: %v", err)
	}
	if err := c.ImportWorkflow(t, modelName, modelVersion, sortSimpleWorkflowJSON); err != nil {
		t.Fatalf("ImportWorkflow: %v", err)
	}
}

// assertSortedIDs verifies that the search results carry exactly the given IDs
// in the specified order.  label is used in error messages to identify the
// call site (e.g. "asc", "desc").
func assertSortedIDs(t *testing.T, label string, results []client.EntityResult, wantIDs []string) {
	t.Helper()
	if len(results) != len(wantIDs) {
		t.Errorf("[%s] want %d results, got %d", label, len(wantIDs), len(results))
		return
	}
	for i, want := range wantIDs {
		if got := results[i].Meta.ID; got != want {
			t.Errorf("[%s] result[%d] id=%q, want %q", label, i, got, want)
		}
	}
}

// RunSearchSortDataText seeds three entities with distinct string names
// (Charlie, Alice, Bob) and verifies that sort=name:asc returns them in
// ascending lexicographic order and sort=name:desc returns them in descending
// order.  This is the baseline cross-backend text-sort contract.
func RunSearchSortDataText(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-text"
	const modelVersion = 1
	setupSortModel(t, c, modelName, modelVersion)

	charlieID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"Charlie","amount":30,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity Charlie: %v", err)
	}
	aliceID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"Alice","amount":10,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity Alice: %v", err)
	}
	bobID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"Bob","amount":20,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity Bob: %v", err)
	}

	assertSortedBothDoors(t, c, modelName, modelVersion, sortMatchAll, []string{"name:asc"}, "name:asc", []string{
		aliceID.String(), bobID.String(), charlieID.String(),
	})

	assertSortedBothDoors(t, c, modelName, modelVersion, sortMatchAll, []string{"name:desc"}, "name:desc", []string{
		charlieID.String(), bobID.String(), aliceID.String(),
	})
}

// RunSearchSortDataDate: a data field declared as one date type sorts
// chronologically on every backend, in both directions and with and without a
// limit; a JSON null and an absent value, which are no date, come last in
// both directions, in entity id order. LIMIT is the exact matched count: one
// below it is bounded-or-fail territory, not a truncated page (ordered top-N
// lives in async search). RunSearchSubMillisecondDates covers precision and
// offsets.
func RunSearchSortDataDate(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-data-temporal"
	const modelVersion = 1
	// Sample "2020-01-01" content-sniffs to LocalDate, and the second sample
	// adds null, so $.when is declared [LocalDate, Null] — a data temporal
	// field, which may hold null.
	if err := c.ImportModel(t, modelName, modelVersion, `{"name":"seed","amount":0,"status":"new","when":"2020-01-01"}`); err != nil {
		t.Fatalf("ImportModel (date sample): %v", err)
	}
	setupSortModelWithSample(t, c, modelName, modelVersion,
		`{"name":"seed","amount":0,"status":"new","when":null}`)

	// Inserted out of chronological order to prove the sort is applied.
	janID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"jan","amount":1,"status":"new","when":"2024-01-15"}`)
	if err != nil {
		t.Fatalf("CreateEntity 2024-01-15: %v", err)
	}
	sepID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"sep","amount":2,"status":"new","when":"2024-09-09"}`)
	if err != nil {
		t.Fatalf("CreateEntity 2024-09-09: %v", err)
	}
	decID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"dec","amount":3,"status":"new","when":"2023-12-31"}`)
	if err != nil {
		t.Fatalf("CreateEntity 2023-12-31: %v", err)
	}
	junID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"jun","amount":4,"status":"new","when":"2025-06-01"}`)
	if err != nil {
		t.Fatalf("CreateEntity 2025-06-01: %v", err)
	}

	nullID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"null","amount":5,"status":"new","when":null}`)
	if err != nil {
		t.Fatalf("CreateEntity when null: %v", err)
	}
	absentID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"absent","amount":6,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity when absent: %v", err)
	}
	// The values that are no date, in entity id order in both directions.
	last := []string{nullID.String(), absentID.String()}
	sort.Strings(last)

	// Ascending: 2023-12-31, 2024-01-15, 2024-09-09, 2025-06-01, then null
	// and absent.
	ascWant := append([]string{decID.String(), janID.String(), sepID.String(), junID.String()}, last...)
	assertSortedBothDoors(t, c, modelName, modelVersion, sortMatchAll, []string{"when:asc"}, "when:asc", ascWant)

	// Descending reverses the dates; null and absent stay last.
	descWant := append([]string{junID.String(), sepID.String(), janID.String(), decID.String()}, last...)
	assertSortedBothDoors(t, c, modelName, modelVersion, sortMatchAll, []string{"when:desc"}, "when:desc", descWant)

	// LIMIT equal to the matched count (6) → the pushed LIMIT still succeeds
	// and returns the full order, on every backend, in both directions.
	for _, tc := range []struct {
		key  string
		want []string
	}{{"when:asc", ascWant}, {"when:desc", descWant}} {
		atLimit, err := c.SyncSearchSortedLimit(t, modelName, modelVersion, sortMatchAll, []string{tc.key}, len(tc.want))
		if err != nil {
			t.Fatalf("SyncSearchSortedLimit %s LIMIT %d: %v", tc.key, len(tc.want), err)
		}
		assertSortedIDs(t, tc.key+" at the limit", atLimit, tc.want)
	}
}

// RunSearchSortDataNumeric seeds entities with amounts 9, 100, 10 and asserts
// that sort=amount:asc returns them in numeric order (9→10→100), not in the
// lexicographic order that string comparison would produce (10→100→9).
// This scenario is the explicit guard for the lexical-vs-numeric divergence
// across backends.
func RunSearchSortDataNumeric(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-numeric"
	const modelVersion = 1
	setupSortModel(t, c, modelName, modelVersion)

	// Inserted in non-sorted order to prove sorting is applied.
	id9, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"nine","amount":9,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity 9: %v", err)
	}
	id100, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"hundred","amount":100,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity 100: %v", err)
	}
	id10, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"ten","amount":10,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity 10: %v", err)
	}

	// Numeric ascending: 9 < 10 < 100.
	// Lexicographic ascending would give: "10" < "100" < "9" — wrong.
	assertSortedBothDoors(t, c, modelName, modelVersion, sortMatchAll, []string{"amount:asc"}, "amount:asc", []string{
		id9.String(), id10.String(), id100.String(),
	})
}

// RunSearchSortDataBool seeds one entity with active=false and one with
// active=true.  Asserts that sort=active:asc places false before true (the
// canonical false<true ordering) and sort=active:desc reverses it.
// This guards divergence between SQLite's 0/1 storage, Postgres's ::boolean
// cast, and the Go cmpBool comparator in the in-memory path.
func RunSearchSortDataBool(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-bool"
	const modelVersion = 1
	// Schema must include a boolean field so the engine infers OrderBool.
	setupSortModelWithSample(t, c, modelName, modelVersion,
		`{"name":"Test","amount":10,"status":"new","active":true}`)

	falseID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"inactive","amount":1,"status":"new","active":false}`)
	if err != nil {
		t.Fatalf("CreateEntity false: %v", err)
	}
	trueID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"active","amount":2,"status":"new","active":true}`)
	if err != nil {
		t.Fatalf("CreateEntity true: %v", err)
	}

	// Ascending: false < true.
	assertSortedBothDoors(t, c, modelName, modelVersion, sortMatchAll, []string{"active:asc"}, "active:asc", []string{falseID.String(), trueID.String()})

	// Descending: true > false.
	assertSortedBothDoors(t, c, modelName, modelVersion, sortMatchAll, []string{"active:desc"}, "active:desc", []string{trueID.String(), falseID.String()})
}

// RunSearchSortMetaCreationDate seeds four entities (A, B, C, D) and asserts
// that sort=@creationDate:asc returns them in the order of the creation dates
// the store reports, at full precision, with entity_id as the tiebreaker. The
// server assigns the dates, so the expected order is computed from the dates
// read back; B and C are created back-to-back, so they can lie less than a
// millisecond apart.
func RunSearchSortMetaCreationDate(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-date"
	const modelVersion = 1
	setupSortModel(t, c, modelName, modelVersion)

	aID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"alpha","amount":1,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity A: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	bID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"beta","amount":2,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity B: %v", err)
	}
	// No sleep: B and C are as close together as possible.
	cID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"gamma","amount":3,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity C: %v", err)
	}

	time.Sleep(2 * time.Millisecond)
	dID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"delta","amount":4,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity D: %v", err)
	}

	type eCreation struct {
		id string
		at time.Time
	}

	ids := []uuid.UUID{aID, bID, cID, dID}
	entries := make([]eCreation, 0, len(ids))
	for _, id := range ids {
		ent, err := c.GetEntity(t, id)
		if err != nil {
			t.Fatalf("GetEntity(%s): %v", id, err)
		}
		entries = append(entries, eCreation{
			id: ent.Meta.ID,
			at: ent.Meta.CreationDate,
		})
	}

	sort.SliceStable(entries, func(i, j int) bool {
		if c := entries[i].at.Compare(entries[j].at); c != 0 {
			return c < 0
		}
		return entries[i].id < entries[j].id // entity_id ascending tiebreaker
	})

	wantIDs := make([]string, len(entries))
	for i, e := range entries {
		wantIDs[i] = e.id
	}

	results, err := c.SyncSearchSorted(t, modelName, modelVersion, sortMatchAll, []string{"@creationDate:asc"})
	if err != nil {
		t.Fatalf("SyncSearchSorted: %v", err)
	}
	assertSortedIDs(t, "@creationDate:asc", results, wantIDs)
}

// RunSearchSortMetaState seeds two entities in CREATED state, promotes one to
// APPROVED via the manual approve transition, and asserts that sort=@state:asc
// places the APPROVED entity before the CREATED one (lexicographic order).
func RunSearchSortMetaState(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-state"
	const modelVersion = 1
	// searchWorkflowJSON includes the manual "approve" transition (CREATED→APPROVED).
	setupSearchModel(t, c, modelName, modelVersion)

	aliceID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"Alice","amount":100,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity Alice: %v", err)
	}
	bobID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"Bob","amount":50,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity Bob: %v", err)
	}

	// Promote Alice to APPROVED via the manual transition.
	if err := c.UpdateEntity(t, aliceID, "approve", `{"name":"Alice","amount":100,"status":"approved"}`); err != nil {
		t.Fatalf("UpdateEntity (approve Alice): %v", err)
	}

	// APPROVED < CREATED lexicographically → Alice first.
	results, err := c.SyncSearchSorted(t, modelName, modelVersion, sortMatchAll, []string{"@state:asc"})
	if err != nil {
		t.Fatalf("SyncSearchSorted: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("want 2 results, got %d", len(results))
	}
	if results[0].Meta.ID != aliceID.String() {
		t.Errorf("result[0] id=%q, want aliceID=%q (APPROVED before CREATED)", results[0].Meta.ID, aliceID.String())
	}
	if results[0].Meta.State != "APPROVED" {
		t.Errorf("result[0] state=%q, want APPROVED", results[0].Meta.State)
	}
	if results[1].Meta.ID != bobID.String() {
		t.Errorf("result[1] id=%q, want bobID=%q (CREATED)", results[1].Meta.ID, bobID.String())
	}
	if results[1].Meta.State != "CREATED" {
		t.Errorf("result[1] state=%q, want CREATED", results[1].Meta.State)
	}
}

// RunSearchSortMultiKeyTiebreaker creates two entities with an identical
// primary sort-key value (amount=50) and asserts they are resolved by the
// entity_id ascending tiebreaker — the canonical rule that SQL and in-memory
// backends must both apply when rows are equal under all explicit keys.
func RunSearchSortMultiKeyTiebreaker(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-tiebreak"
	const modelVersion = 1
	setupSortModel(t, c, modelName, modelVersion)

	e1ID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"entity-one","amount":50,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity E1: %v", err)
	}
	e2ID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"entity-two","amount":50,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity E2: %v", err)
	}

	results, err := c.SyncSearchSorted(t, modelName, modelVersion, sortMatchAll, []string{"amount:asc"})
	if err != nil {
		t.Fatalf("SyncSearchSorted: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("want 2 results, got %d", len(results))
	}

	// Entity_id ascending tiebreaker: lexicographically smaller UUID first.
	wantFirst, wantSecond := e1ID.String(), e2ID.String()
	if wantFirst > wantSecond {
		wantFirst, wantSecond = wantSecond, wantFirst
	}
	if results[0].Meta.ID != wantFirst {
		t.Errorf("result[0] id=%q, want %q (entity_id tiebreaker, lexicographically first)", results[0].Meta.ID, wantFirst)
	}
	if results[1].Meta.ID != wantSecond {
		t.Errorf("result[1] id=%q, want %q (entity_id tiebreaker, lexicographically second)", results[1].Meta.ID, wantSecond)
	}
}

// RunSearchSortNullsLast seeds three entities: A (score=5), B (no score field),
// and C (score=10).  Asserts that for both ascending and descending sort on
// score, the entity with a missing score field sorts LAST regardless of
// direction — the canonical nulls-last behaviour.
func RunSearchSortNullsLast(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-nulls"
	const modelVersion = 1
	// Schema must include score so it is a known, typed sortable field.
	setupSortModelWithSample(t, c, modelName, modelVersion,
		`{"name":"Test","amount":10,"status":"new","score":1}`)

	aID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"a","amount":1,"status":"new","score":5}`)
	if err != nil {
		t.Fatalf("CreateEntity A (score=5): %v", err)
	}
	bID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"b","amount":2,"status":"new"}`) // no score
	if err != nil {
		t.Fatalf("CreateEntity B (no score): %v", err)
	}
	cID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"c","amount":3,"status":"new","score":10}`)
	if err != nil {
		t.Fatalf("CreateEntity C (score=10): %v", err)
	}

	// Ascending: 5 < 10 < null-last → A, C, B.
	assertSortedBothDoors(t, c, modelName, modelVersion, sortMatchAll, []string{"score:asc"}, "score:asc", []string{aID.String(), cID.String(), bID.String()})

	// Descending: 10 > 5 > null-last → C, A, B.
	assertSortedBothDoors(t, c, modelName, modelVersion, sortMatchAll, []string{"score:desc"}, "score:desc", []string{cID.String(), aID.String(), bID.String()})
}

// RunSearchSortPointInTime creates two entities (A="Zulu", B="Alpha"), records
// a snapshot timestamp, updates A's name to "Bravo", then verifies that a
// sorted search at the snapshot sees the old names in sort order while the
// current sorted search sees the updated name.  Guards sort + PIT interaction
// across all backends.
func RunSearchSortPointInTime(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-pit"
	const modelVersion = 1
	setupSortModel(t, c, modelName, modelVersion)

	aID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"Zulu","amount":1,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity A: %v", err)
	}
	bID, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"Alpha","amount":2,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity B: %v", err)
	}

	// Capture t1 at B's creation so both entities exist in the snapshot.
	t1 := LatestChangeTime(t, c, bID)

	// Space ≥1 ms so the update lands in a strictly later millisecond.
	time.Sleep(2 * time.Millisecond)

	// Update A's name; at t1 it was still "Zulu".
	if err := c.UpdateEntityData(t, aID, `{"name":"Bravo","amount":1,"status":"new"}`); err != nil {
		t.Fatalf("UpdateEntityData A: %v", err)
	}

	// At snapshot t1: sort by name:asc → [Alpha(B), Zulu(A)].
	atT1, err := c.SyncSearchSortedAt(t, modelName, modelVersion, sortMatchAll, []string{"name:asc"}, t1)
	if err != nil {
		t.Fatalf("SyncSearchSortedAt(t1): %v", err)
	}
	assertSortedIDs(t, "@t1 name:asc", atT1, []string{bID.String(), aID.String()})
	if len(atT1) == 2 {
		if got := atT1[1].Data["name"]; got != "Zulu" {
			t.Errorf("@t1 result[1] name=%q, want Zulu (snapshot must predate update)", got)
		}
	}

	// Current view: sort by name:asc → [Alpha(B), Bravo(A)].
	nowResults, err := c.SyncSearchSorted(t, modelName, modelVersion, sortMatchAll, []string{"name:asc"})
	if err != nil {
		t.Fatalf("SyncSearchSorted(now): %v", err)
	}
	assertSortedIDs(t, "now name:asc", nowResults, []string{bID.String(), aID.String()})
	if len(nowResults) == 2 {
		if got := nowResults[1].Data["name"]; got != "Bravo" {
			t.Errorf("now result[1] name=%q, want Bravo (update must be visible)", got)
		}
	}
}

// RunSearchSortDataFieldNamedMeta seeds entities with a top-level data field
// literally named "meta" (e.g. {"meta":{"label":{"x":"gamma"}}}) and sorts by
// the data path "meta.label.x:asc" (no @ prefix).  Asserts the sort resolves
// correctly as a DATA field — the @ prefix is the only discriminator between
// system meta and a data field named "meta".
func RunSearchSortDataFieldNamedMeta(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-metafield"
	const modelVersion = 1
	// Schema must include the nested data field "meta.label.x".
	setupSortModelWithSample(t, c, modelName, modelVersion,
		`{"name":"Test","amount":10,"status":"new","meta":{"label":{"x":"default"}}}`)

	// Create in reverse sort order to prove sorting is applied.
	e1ID, err := c.CreateEntity(t, modelName, modelVersion,
		`{"name":"e1","amount":1,"status":"new","meta":{"label":{"x":"gamma"}}}`)
	if err != nil {
		t.Fatalf("CreateEntity E1: %v", err)
	}
	e2ID, err := c.CreateEntity(t, modelName, modelVersion,
		`{"name":"e2","amount":2,"status":"new","meta":{"label":{"x":"alpha"}}}`)
	if err != nil {
		t.Fatalf("CreateEntity E2: %v", err)
	}
	e3ID, err := c.CreateEntity(t, modelName, modelVersion,
		`{"name":"e3","amount":3,"status":"new","meta":{"label":{"x":"beta"}}}`)
	if err != nil {
		t.Fatalf("CreateEntity E3: %v", err)
	}

	// Sort by data path meta.label.x ascending: alpha < beta < gamma → E2, E3, E1.
	assertSortedBothDoors(t, c, modelName, modelVersion, sortMatchAll, []string{"meta.label.x:asc"}, "meta.label.x:asc", []string{
		e2ID.String(), e3ID.String(), e1ID.String(),
	})
}

// RunSearchNoSortDefaultOrder creates three entities and asserts that a search
// with NO sort parameter returns them in entity_id ascending order on every
// backend.  This is the MAJOR-1 regression guard: the memory backend's GetAll
// returns Go map-iteration order (non-deterministic) unless sortEntities is
// called unconditionally with the entity_id tiebreaker even when no specs are
// supplied.  SQL backends default to ORDER BY entity_id naturally, so the
// guard specifically pins that memory matches SQL without an explicit sort param.
func RunSearchNoSortDefaultOrder(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-sort-nosort"
	const modelVersion = 1
	setupSortModel(t, c, modelName, modelVersion)

	// Insert in non-UUID-lexicographic order to maximise the chance of
	// catching a non-deterministic backend.
	id1, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"C","amount":3,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity 1: %v", err)
	}
	id2, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"A","amount":1,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity 2: %v", err)
	}
	id3, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"B","amount":2,"status":"new"}`)
	if err != nil {
		t.Fatalf("CreateEntity 3: %v", err)
	}

	// No sort keys — must return entity_id ascending on every backend.
	results, err := c.SyncSearch(t, modelName, modelVersion, sortMatchAll)
	if err != nil {
		t.Fatalf("SyncSearch: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("want 3 results, got %d", len(results))
	}

	// Compute expected order: lexicographic sort on the UUID strings.
	wantIDs := []string{id1.String(), id2.String(), id3.String()}
	sort.Strings(wantIDs)

	assertSortedIDs(t, "no-sort default", results, wantIDs)
}
