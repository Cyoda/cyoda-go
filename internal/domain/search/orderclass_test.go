package search

import (
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// TestResolveOrderBy_DataTypes: a field of one date or time type orders
// chronologically by that type; one of several string-kind types has no single
// chronological order and orders by its text; every other field by its class.
func TestResolveOrderBy_DataTypes(t *testing.T) {
	const none = schema.DataType(0) // OrderSpec.Type left unset
	cases := []struct {
		name     string
		in       []schema.DataType
		wantKind spi.OrderKind
		wantType schema.DataType
		isErr    bool
	}{
		{"local date", []schema.DataType{schema.LocalDate}, spi.OrderTemporal, schema.LocalDate, false},
		{"local date-time", []schema.DataType{schema.LocalDateTime}, spi.OrderTemporal, schema.LocalDateTime, false},
		{"local time", []schema.DataType{schema.LocalTime}, spi.OrderTemporal, schema.LocalTime, false},
		{"year", []schema.DataType{schema.Year}, spi.OrderTemporal, schema.Year, false},
		{"year and month", []schema.DataType{schema.YearMonth}, spi.OrderTemporal, schema.YearMonth, false},
		{"zoned date-time", []schema.DataType{schema.ZonedDateTime}, spi.OrderTemporal, schema.ZonedDateTime, false},
		{"nullable local date", []schema.DataType{schema.LocalDate, schema.Null}, spi.OrderTemporal, schema.LocalDate, false},
		{"null before local date", []schema.DataType{schema.Null, schema.LocalDate}, spi.OrderTemporal, schema.LocalDate, false},
		{"text", []schema.DataType{schema.String}, spi.OrderText, none, false},
		{"text and a date", []schema.DataType{schema.String, schema.LocalDate}, spi.OrderText, none, false},
		{"a date and text", []schema.DataType{schema.LocalDate, schema.String}, spi.OrderText, none, false},
		{"two date types", []schema.DataType{schema.LocalDate, schema.Year}, spi.OrderText, none, false},
		{"integer", []schema.DataType{schema.Integer}, spi.OrderNumeric, none, false},
		{"boolean", []schema.DataType{schema.Boolean}, spi.OrderBool, none, false},
		{"number and a date", []schema.DataType{schema.Integer, schema.LocalDate}, 0, none, true},
		{"number and text", []schema.DataType{schema.Integer, schema.String}, 0, none, true},
		{"byte array", []schema.DataType{schema.ByteArray}, 0, none, true},
		{"null only", []schema.DataType{schema.Null}, 0, none, true},
		{"no type", nil, 0, none, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := resolveOrderBy([]OrderKey{{Path: "f", Source: spi.SourceData}},
				map[string]schema.FieldDescriptor{"$.f": {Path: "$.f", Types: c.in}})
			if c.isErr {
				if err == nil {
					t.Fatalf("want an error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := spi.OrderSpec{Path: "f", Source: spi.SourceData, Kind: c.wantKind, Type: c.wantType}
			if got[0] != want {
				t.Fatalf("got %+v, want %+v", got[0], want)
			}
		})
	}
}
