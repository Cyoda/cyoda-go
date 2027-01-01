package schema

import (
	"fmt"
	"slices"

	spi "github.com/cyoda/cyoda-go-spi"
)

// FieldDateTypes returns the date and time types the field at path declares in
// n. The set is never nil: a field that declares none, or a path n does not
// have, gives an empty set.
func FieldDateTypes(n *ModelNode, path string) spi.DateTypeSet {
	return spi.NewDateTypeSet(n.FieldsMap()[path].Types...)
}

// RecordUniqueKeys returns a copy of keys in which each key's DateTypes is
// the record of its fields' date and time types in n, one set per field. A
// record already on a key is replaced: the record comes from the schema only.
// keys is not modified.
func RecordUniqueKeys(n *ModelNode, keys []spi.UniqueKey) []spi.UniqueKey {
	out := make([]spi.UniqueKey, len(keys))
	for i, k := range keys {
		record := make([]spi.DateTypeSet, len(k.Fields))
		for j, f := range k.Fields {
			record[j] = FieldDateTypes(n, f)
		}
		out[i] = spi.UniqueKey{ID: k.ID, Fields: slices.Clone(k.Fields), DateTypes: record}
	}
	return out
}

// CheckKeyDateTypes refuses an extended schema in which a unique-key field
// declares a date or time type its key does not record. A claim token types a
// string by the key's record alone, so the record must keep matching the
// field's date and time types: a key field gains none after the key is
// defined. Every other type may be added, STRING included, since a string
// whose date type is not recorded is claimed as text either way.
//
// The refusal is a *UniqueKeyDefError naming the key, the field and the type.
// A key with no record cannot be checked; that is an internal error.
func CheckKeyDateTypes(extended *ModelNode, keys []spi.UniqueKey) error {
	for _, k := range keys {
		if len(k.DateTypes) != len(k.Fields) {
			return fmt.Errorf("unique key %q has %d date-type records for %d fields", k.ID, len(k.DateTypes), len(k.Fields))
		}
		for i, f := range k.Fields {
			for _, t := range FieldDateTypes(extended, f) {
				if !slices.Contains(k.DateTypes[i], t) {
					return &UniqueKeyDefError{Reason: fmt.Sprintf(
						"key %q: field %q would gain the type %s, and a unique-key field gains no date or time type after the key is defined; "+
							"a model that holds entities cannot gain it, since unlocking a model needs it to be empty; "+
							"once the field declares STRING, such a value is accepted as text",
						k.ID, f, t)}
				}
			}
		}
	}
	return nil
}
