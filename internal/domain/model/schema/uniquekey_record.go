package schema

import (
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
