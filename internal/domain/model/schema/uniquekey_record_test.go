package schema

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// leafOf returns a leaf declaring every type in types.
func leafOf(types ...DataType) *ModelNode {
	n := NewLeafNode(types[0])
	n.AddScalarTypes(types[1:]...)
	return n
}

func TestFieldDateTypes(t *testing.T) {
	root := NewObjectNode()
	root.SetChild("d", leafOf(LocalDate, String))
	root.SetChild("n", leafOf(Integer))
	root.SetChild("z", leafOf(ZonedDateTime, LocalDate))

	for _, c := range []struct {
		path string
		want spi.DateTypeSet
	}{
		{"$.d", spi.NewDateTypeSet(LocalDate)},
		{"$.n", spi.DateTypeSet{}},
		{"$.z", spi.NewDateTypeSet(ZonedDateTime, LocalDate)},
	} {
		got := FieldDateTypes(root, c.path)
		if got == nil {
			t.Errorf("FieldDateTypes(%s) = nil; want a set, empty when the field has no date type", c.path)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("FieldDateTypes(%s) = %v; want %v", c.path, got, c.want)
		}
	}
}

func TestRecordUniqueKeys(t *testing.T) {
	root := NewObjectNode()
	root.SetChild("d", leafOf(ZonedDateTime))
	root.SetChild("s", leafOf(String))

	in := []spi.UniqueKey{
		{ID: "ds", Fields: []string{"$.d", "$.s"}},
		// A record already on a key is not the schema's: it is replaced.
		{ID: "d", Fields: []string{"$.d"}, DateTypes: []spi.DateTypeSet{spi.NewDateTypeSet(LocalDate)}},
	}
	got := RecordUniqueKeys(root, in)

	want := []spi.UniqueKey{
		{ID: "ds", Fields: []string{"$.d", "$.s"},
			DateTypes: []spi.DateTypeSet{spi.NewDateTypeSet(ZonedDateTime), {}}},
		{ID: "d", Fields: []string{"$.d"},
			DateTypes: []spi.DateTypeSet{spi.NewDateTypeSet(ZonedDateTime)}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RecordUniqueKeys = %+v; want %+v", got, want)
	}

	// The input keys are left as they were: the result is a copy.
	if in[0].DateTypes != nil {
		t.Errorf("input key %q gained a record %v; want the input unchanged", in[0].ID, in[0].DateTypes)
	}
	if !reflect.DeepEqual(in[1].DateTypes, []spi.DateTypeSet{spi.NewDateTypeSet(LocalDate)}) {
		t.Errorf("input key %q record = %v; want it unchanged", in[1].ID, in[1].DateTypes)
	}
	got[0].Fields[0] = "$.changed"
	if in[0].Fields[0] != "$.d" {
		t.Errorf("result shares Fields with the input")
	}
}

func TestCheckKeyDateTypes(t *testing.T) {
	keys := []spi.UniqueKey{{
		ID:        "d-key",
		Fields:    []string{"$.d"},
		DateTypes: []spi.DateTypeSet{spi.NewDateTypeSet(LocalDate)},
	}}
	for _, c := range []struct {
		name     string
		extended []DataType
		refused  []DataType // the type the refusal names; empty: accepted
	}{
		{"gains a date type", []DataType{LocalDate, ZonedDateTime}, []DataType{ZonedDateTime}},
		{"gains STRING", []DataType{LocalDate, String}, nil},
		{"gains INTEGER", []DataType{LocalDate, Integer}, nil},
		{"gains BOOLEAN", []DataType{LocalDate, Boolean}, nil},
		{"unchanged", []DataType{LocalDate}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := NewObjectNode()
			root.SetChild("d", leafOf(c.extended...))
			err := CheckKeyDateTypes(root, keys)
			if len(c.refused) == 0 {
				if err != nil {
					t.Fatalf("CheckKeyDateTypes = %v; want nil", err)
				}
				return
			}
			var de *UniqueKeyDefError
			if !errors.As(err, &de) {
				t.Fatalf("CheckKeyDateTypes = %v (%T); want a *UniqueKeyDefError", err, err)
			}
			for _, want := range []string{`"d-key"`, `"$.d"`, c.refused[0].String(), "STRING", "empty"} {
				if !strings.Contains(de.Reason, want) {
					t.Errorf("Reason %q does not name %s", de.Reason, want)
				}
			}
		})
	}
}

// A key with no record cannot be checked: that is an internal error, never a
// refusal answered to the client.
func TestCheckKeyDateTypes_NoRecord(t *testing.T) {
	root := NewObjectNode()
	root.SetChild("d", leafOf(LocalDate))
	err := CheckKeyDateTypes(root, []spi.UniqueKey{{ID: "d-key", Fields: []string{"$.d"}}})
	if err == nil {
		t.Fatal("CheckKeyDateTypes accepted a key with no record")
	}
	var de *UniqueKeyDefError
	if errors.As(err, &de) {
		t.Fatalf("a key with no record is an internal error, not a refusal: %v", err)
	}
}
