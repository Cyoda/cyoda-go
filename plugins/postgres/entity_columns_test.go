package postgres

import (
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// TestValidateEntityData_RefusesNull pins the handling of an entity whose Data
// is the JSON literal null. It is reachable from the processor return path: a
// compute node returning {"data":null} yields Data = []byte("null"), which is
// non-empty and decodes without error into a nil map. Stored, it would read
// back as a document that is not an object; the write must fail instead, so
// the caller's normal error path rolls the transaction back.
func TestValidateEntityData_RefusesNull(t *testing.T) {
	_, err := validateEntityData([]byte("null"))
	if err == nil {
		t.Fatal("validateEntityData accepted null; want an error")
	}
	if !strings.Contains(err.Error(), "object") {
		t.Errorf("error %q does not say that entity data must be a JSON object", err)
	}
}

// TestValidateEntityData_RefusesNonObject covers the other shapes that are
// valid JSON but not an entity document.
func TestValidateEntityData_RefusesNonObject(t *testing.T) {
	for _, data := range []string{`[1,2]`, `"hello"`, `42`, `true`, `{`} {
		if _, err := validateEntityData([]byte(data)); err == nil {
			t.Errorf("validateEntityData accepted %s; want an error", data)
		}
	}
}

// TestValidateEntityData_StoresTheData pins that the stored document is the
// data itself, a top-level "_meta" field included, and that empty data is
// stored as the empty object.
func TestValidateEntityData_StoresTheData(t *testing.T) {
	for data, want := range map[string]string{
		``:                                `{}`,
		`{}`:                              `{}`,
		`{"_meta":{"state":"x"},"a":1}`:   `{"_meta":{"state":"x"},"a":1}`,
		`{"b": [1, {"c": null}], "a": 2}`: `{"b": [1, {"c": null}], "a": 2}`,
	} {
		got, err := validateEntityData([]byte(data))
		if err != nil {
			t.Errorf("validateEntityData(%q): %v", data, err)
			continue
		}
		if string(got) != want {
			t.Errorf("validateEntityData(%q) = %s, want %s", data, got, want)
		}
	}
}

// TestEntityDataOut_EmptyObjectIsData pins that an empty payload reads back as
// `{}`, not as no data. A consumer decodes Data directly; decoding a
// zero-length slice fails, which once made the entity — and every list of its
// model — fail with a 500.
func TestEntityDataOut_EmptyObjectIsData(t *testing.T) {
	got, err := entityDataOut([]byte(`{}`))
	if err != nil {
		t.Fatalf("entityDataOut: %v", err)
	}
	if string(got) != `{}` {
		t.Errorf("entityDataOut({}) = %q, want {}", got)
	}
}

// TestEntityDataOut_RefusesNonObject pins that a stored document that is not
// an object fails the read instead of being returned as data. (A JSON null
// document cannot be stored: the write path refuses it, and 000019 refuses
// any document that is not an object.)
func TestEntityDataOut_RefusesNonObject(t *testing.T) {
	for _, doc := range []string{`[1]`, ``} {
		if _, err := entityDataOut([]byte(doc)); err == nil {
			t.Errorf("entityDataOut(%q) returned no error", doc)
		}
	}
}

// TestEntityRow_BuildsMetaFromColumns pins that every metadata field comes
// from its column, attribution kinds and executor included, and that empty
// attribution columns read back as the zero values, never synthesized.
func TestEntityRow_BuildsMetaFromColumns(t *testing.T) {
	r := entityRow{
		meta: spi.EntityMeta{
			ID: "e1", ModelRef: spi.ModelRef{EntityName: "m", ModelVersion: "1"}, Version: 3,
			State: "S", TransitionForLatestSave: "t", ChangeType: "UPDATED", ChangeUser: "u", TransactionID: "tx",
		},
		tenantID: "ten", userKind: "user", executorID: "svc", executorKd: "service",
		doc: []byte(`{"_meta":{"state":"mine"}}`),
	}
	e, err := r.entity()
	if err != nil {
		t.Fatalf("entity: %v", err)
	}
	want := r.meta
	want.TenantID = "ten"
	want.ChangeUserKind = spi.PrincipalUser
	want.ChangeExecutor = spi.Principal{ID: "svc", Kind: spi.PrincipalService}
	if e.Meta != want {
		t.Errorf("meta:\n  got  %+v\n  want %+v", e.Meta, want)
	}
	if string(e.Data) != `{"_meta":{"state":"mine"}}` {
		t.Errorf("data = %s, want the document unchanged", e.Data)
	}

	legacy := entityRow{doc: []byte(`{}`)}
	e, err = legacy.entity()
	if err != nil {
		t.Fatalf("entity: %v", err)
	}
	if e.Meta.ChangeUserKind != "" || e.Meta.ChangeExecutor != (spi.Principal{}) {
		t.Errorf("empty attribution columns read back as %q / %+v, want zero values", e.Meta.ChangeUserKind, e.Meta.ChangeExecutor)
	}
}

// TestMetaFieldColumns_AreVersionColumns: at an instant, pitChangedDocs
// applies the metadata conjuncts directly above the choice of the version,
// inside a lateral where the database has no period table. An unqualified
// column resolves to the version row there only if the version row has it. A
// metaFieldColumn column missing from versionMetaColumnList would resolve to
// the entity's current row instead: a filter on today's value in an as-at read.
func TestMetaFieldColumns_AreVersionColumns(t *testing.T) {
	versionCols := map[string]bool{}
	for _, c := range strings.Split(versionMetaColumnList, ",") {
		c = strings.TrimSpace(c)
		if i := strings.LastIndex(c, " AS "); i >= 0 {
			c = c[i+len(" AS "):]
		}
		versionCols[strings.TrimPrefix(c, "ev.")] = true
	}
	for field, col := range metaFieldColumn {
		if !versionCols[col] {
			t.Errorf("meta field %q: column %q is not a column of versionMetaColumnList (%v)", field, col, versionCols)
		}
	}
}
