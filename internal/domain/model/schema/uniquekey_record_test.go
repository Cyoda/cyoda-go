package schema

import (
	"reflect"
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
