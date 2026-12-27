package sqlite

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/tidwall/gjson"

	spi "github.com/cyoda/cyoda-go-spi"
)

// SQLite runs in this process, so where SQL has no equal of a kernel rule the
// statement calls the rule itself, as a function. Every function below takes
// the JSON text of a stored value (data -> path), NULL when it is absent. They
// are registered DETERMINISTIC, so an operator can index an expression over
// one, and INNOCUOUS, so such an index is usable whatever trusted_schema says.
// The key functions (cyoda_date_key, cyoda_number_order, cyoda_string_key,
// cyoda_bool_key) return a value or NULL for every argument, never an error,
// which would fail every write of a row an index over one covers.
//
// A database file with an index over one of them needs the function on every
// connection that writes the indexed table: SQLite has no copy of a Go
// function. Every connection this plugin opens registers them (openDB). An
// index over one holds its results, so a change to what one returns is a
// change to stored data (TestFunctions_Golden pins them).

// openDB opens a pool whose connections have the functions of this file.
func openDB(dsn string) (*sql.DB, error) {
	return driver.Open(dsn, func(c *sqlite3.Conn) error {
		const flags = sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS
		for _, f := range []struct {
			name  string
			nArg  int
			apply sqlite3.ScalarFunction
		}{
			{"cyoda_group_key", 2, sqlGroupKey},
			{"cyoda_date_key", 2, sqlDateKey},
			{"cyoda_number_order", 1, sqlNumberOrder},
			{"cyoda_string_key", 1, sqlStringKey},
			{"cyoda_bool_key", 1, sqlBoolKey},
			{"cyoda_sort_tail", 3, sqlSortTail},
			{"cyoda_sort_tail", 4, sqlSortTail},
		} {
			if err := c.CreateFunction(f.name, f.nArg, flags, f.apply); err != nil {
				return fmt.Errorf("create function %s: %w", f.name, err)
			}
		}
		return nil
	})
}

// groupKeySQL is the group key of the value whose JSON text value gives, on a
// field with the declared types: JSON text, equal for two values exactly when
// their keys are, and NULL for the key nil. A key as JSON text has the same key
// (spi.GroupKeyOfJSON), which reads it back.
func groupKeySQL(value string, declared []spi.DataType) string {
	types := make([]string, len(declared))
	for i, t := range declared {
		types[i] = strconv.Itoa(int(t))
	}
	return fmt.Sprintf("cyoda_group_key(%s, '%s')", value, strings.Join(types, ","))
}

// sqlGroupKey is cyoda_group_key(value, types). A value without a key under
// these types (spi.ErrStaleSchema) is returned as it is: an SQL error would
// lose the kernel's, which reading the key back raises for the same value.
func sqlGroupKey(ctx sqlite3.Context, arg ...sqlite3.Value) {
	if arg[0].Type() == sqlite3.NULL {
		return
	}
	declared, ok := ctx.GetAuxData(1).([]spi.DataType)
	if !ok {
		for t := range strings.SplitSeq(arg[1].Text(), ",") {
			if n, err := strconv.Atoi(t); err == nil {
				declared = append(declared, spi.DataType(n))
			}
		}
		ctx.SetAuxData(1, declared)
	}
	raw := arg[0].RawText()
	key, err := spi.GroupKeyOfJSON(spi.GroupExpr{Kind: spi.GroupExprDataPath, Declared: declared}, raw)
	if err != nil {
		ctx.ResultRawText(raw)
		return
	}
	switch k := key.(type) {
	case nil:
	case json.Number:
		ctx.ResultText(k.String())
	default: // a bool or a string
		text, err := json.Marshal(k)
		if err != nil {
			ctx.ResultError(fmt.Errorf("encode group key: %w", err))
			return
		}
		ctx.ResultRawText(text)
	}
}

// dateKeySQL is the date key of the stored value whose JSON text value gives,
// as a value of the date or time type t: NULL for anything else. The type is
// written as its name, a literal, never bound: an index on the key names the
// literal, and only an identical expression matches it.
func dateKeySQL(value string, t spi.DataType) string {
	return fmt.Sprintf("cyoda_date_key(%s, '%s')", value, t)
}

// sqlDateKey is cyoda_date_key(value, type): for a JSON string that
// spi.ParseTemporalSubtype reads as a value of the type named type, the
// dateKeyBlob of its instant (spi.TemporalValue.At); NULL for any other value,
// and for a type that is no date or time type's name.
func sqlDateKey(ctx sqlite3.Context, arg ...sqlite3.Value) {
	if arg[1].Type() != sqlite3.TEXT {
		return
	}
	t, ok := spi.ParseDataType(arg[1].Text())
	if !ok {
		return
	}
	v, ok := jsonArg(arg[0])
	if !ok || v.Type != gjson.String {
		return
	}
	if tv, ok := spi.ParseTemporalSubtype(v.Str, t); ok {
		ctx.ResultBlob(dateKeyBlob(tv.At()))
	}
}

// sqlNumberOrder is cyoda_number_order(value): for a JSON number, the
// kernel's sort value of its literal as written (spi.NumberSortValue), a REAL
// that is infinite beyond float64 and never -0; NULL for any other value.
func sqlNumberOrder(ctx sqlite3.Context, arg ...sqlite3.Value) {
	if arg[0].Type() == sqlite3.NULL {
		return
	}
	if x, ok := spi.NumberSortValue(arg[0].Text()); ok {
		ctx.ResultFloat(x)
	}
}

// sqlStringKey is cyoda_string_key(value): for a JSON string, the string, which
// SQLite compares by its bytes (BINARY); NULL for any other value.
func sqlStringKey(ctx sqlite3.Context, arg ...sqlite3.Value) {
	if v, ok := jsonArg(arg[0]); ok && v.Type == gjson.String {
		ctx.ResultText(v.Str)
	}
}

// sqlBoolKey is cyoda_bool_key(value): for a JSON boolean, 0 for false and 1
// for true; NULL for any other value.
func sqlBoolKey(ctx sqlite3.Context, arg ...sqlite3.Value) {
	v, ok := jsonArg(arg[0])
	if !ok {
		return
	}
	switch v.Type {
	case gjson.False:
		ctx.ResultInt64(0)
	case gjson.True:
		ctx.ResultInt64(1)
	}
}

// The classes of a data sort, as cyoda_sort_tail names them. A date sort
// names its type instead, by the type's name, which is upper case.
const (
	sortClassNumber  = "number"
	sortClassText    = "text"
	sortClassBoolean = "boolean"
)

// sortTailSQL is the tail term of a data sort (orderByTerms) over the stored
// value's JSON text value, for the sort class class in the direction desc;
// with id set it ends with the row's id, the expression id.
func sortTailSQL(value, class string, desc bool, id string) string {
	d := 0
	if desc {
		d = 1
	}
	if id == "" {
		return fmt.Sprintf("cyoda_sort_tail(%s, '%s', %d)", value, class, d)
	}
	return fmt.Sprintf("cyoda_sort_tail(%s, '%s', %d, %s)", value, class, d, id)
}

// The groups of the tail, in their order: an own value, which the key
// orders, then the strays by kind, then absent and JSON null. These are
// spi.LessByOrder's groups.
const (
	tailOwn byte = iota
	tailNumber
	tailString
	tailBool
	tailComposite
	tailAbsent
)

// sqlSortTail is cyoda_sort_tail(value, class, desc[, id]): a BLOB that,
// compared by its bytes, orders values as spi.LessByOrder orders the values a
// sort's key leaves tied or NULL. It is the value's group byte (tailOwn ...
// tailAbsent); for a stray number, string or boolean its value, encoded so
// that the bytes order as the values do, every byte inverted when desc is 1;
// then the bytes of id when given. An own value has no more than its group,
// so two own values tie on it, as on the kernel's key. The string encoding
// ends in a terminator no prefix of another string has, so id compares only
// between equal strays. Every argument gives a value: it never fails.
func sqlSortTail(ctx sqlite3.Context, arg ...sqlite3.Value) {
	class := arg[1].Text()
	desc := arg[2].Int() == 1
	tail := []byte{tailAbsent}
	if v, ok := jsonArg(arg[0]); ok {
		tail = sortTailOf(v, class, desc)
	}
	if len(arg) == 4 {
		tail = append(tail, arg[3].RawText()...)
	}
	ctx.ResultBlob(tail)
}

// sortTailOf is the tail of the JSON value v, which is present.
func sortTailOf(v gjson.Result, class string, desc bool) []byte {
	var group byte
	var value []byte
	switch v.Type {
	case gjson.Number:
		if class == sortClassNumber {
			return []byte{tailOwn}
		}
		x, _ := spi.NumberSortValue(v.Raw)
		bits := math.Float64bits(x)
		if bits>>63 == 1 {
			bits = ^bits
		} else {
			bits |= 1 << 63
		}
		group, value = tailNumber, binary.BigEndian.AppendUint64(nil, bits)
	case gjson.String:
		if class == sortClassText {
			return []byte{tailOwn}
		}
		if t, ok := spi.ParseDataType(class); ok {
			if _, ok := spi.ParseTemporalSubtype(v.Str, t); ok {
				return []byte{tailOwn}
			}
		}
		for _, c := range []byte(v.Str) {
			if c == 0 {
				value = append(value, 0, 0xFF)
			} else {
				value = append(value, c)
			}
		}
		group, value = tailString, append(value, 0, 0)
	case gjson.True, gjson.False:
		if class == sortClassBoolean {
			return []byte{tailOwn}
		}
		group, value = tailBool, []byte{0}
		if v.Type == gjson.True {
			value[0] = 1
		}
	case gjson.JSON:
		return []byte{tailComposite}
	default: // JSON null
		return []byte{tailAbsent}
	}
	if desc {
		for i := range value {
			value[i] = ^value[i]
		}
	}
	return append([]byte{group}, value...)
}

// jsonArg reads a function's argument as the JSON value it is the text of.
// ok is false for NULL and for a text that is not valid JSON, which has no
// key: read leniently, "trueX" would be true and an unterminated "abc a
// string. The documented argument, data -> '$.p', always gives the stored
// JSON value.
func jsonArg(arg sqlite3.Value) (v gjson.Result, ok bool) {
	if arg.Type() == sqlite3.NULL {
		return gjson.Result{}, false
	}
	text := arg.Text()
	if !gjson.Valid(text) {
		return gjson.Result{}, false
	}
	return gjson.Parse(text), true
}

// dateKeyBlob is the date key of at: its seconds since 1970 with the sign bit
// turned, so that negative seconds sort first, then its nanoseconds, both
// big-endian. Compared as bytes, the keys order as the instants do.
func dateKeyBlob(at time.Time) []byte {
	key := binary.BigEndian.AppendUint64(make([]byte, 0, 12), uint64(at.Unix())^(1<<63))
	return binary.BigEndian.AppendUint32(key, uint32(at.Nanosecond()))
}
