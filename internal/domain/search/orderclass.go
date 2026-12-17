package search

import (
	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// sortClassForData returns the ORDER-BY class of a data leaf with the given
// declared types, and the type it orders by when the class is
// [spi.OrderTemporal].
//
// A field of one date or time type (NULL aside) orders chronologically by that
// type, at full precision, as a range filter on it compares. A field with
// several string-kind types — two date types, or a date and STRING — has no
// single chronological order, so the date classes fold onto text and it orders
// by its stored text.
func sortClassForData(types []schema.DataType) (spi.OrderKind, schema.DataType, error) {
	var declared []schema.DataType
	for _, t := range types {
		if t != schema.Null {
			declared = append(declared, t)
		}
	}
	if len(declared) == 1 {
		kind, err := spi.ClassifyType(declared)
		if err != nil || kind != spi.OrderTemporal {
			return kind, 0, err
		}
		return kind, declared[0], nil
	}
	kind, err := spi.ClassifyTypesFold(declared, func(k spi.OrderKind) spi.OrderKind {
		if k == spi.OrderTemporal {
			return spi.OrderText
		}
		return k
	})
	return kind, 0, err
}
