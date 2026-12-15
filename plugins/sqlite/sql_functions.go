package sqlite

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/tidwall/gjson"

	spi "github.com/cyoda/cyoda-go-spi"
)

// SQLite runs in this process, so where SQL has no equal of a kernel rule the
// statement calls the rule itself, as a function. Both functions below take
// the JSON text of a stored value (data -> path), NULL when it is absent. They
// are deterministic, and no index or view uses them, so a database file does
// not depend on them.

// openDB opens a pool whose connections have the functions of this file.
func openDB(dsn string) (*sql.DB, error) {
	return driver.Open(dsn, func(c *sqlite3.Conn) error {
		const flags = sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS
		if err := c.CreateFunction("cyoda_group_key", 2, flags, sqlGroupKey); err != nil {
			return fmt.Errorf("create function cyoda_group_key: %w", err)
		}
		if err := c.CreateFunction("cyoda_date_order", 3, flags, sqlDateOrder); err != nil {
			return fmt.Errorf("create function cyoda_date_order: %w", err)
		}
		return nil
	})
}

// groupKeySQL is the group key of the value whose JSON text value gives, on a
// field with the declared types: JSON text, equal for two values exactly when
// their keys are, and NULL for the key nil. groupKeyOf reads it back.
func groupKeySQL(value string, declared []spi.DataType) string {
	types := make([]string, len(declared))
	for i, t := range declared {
		types[i] = strconv.Itoa(int(t))
	}
	return fmt.Sprintf("cyoda_group_key(%s, '%s')", value, strings.Join(types, ","))
}

// sqlGroupKey is cyoda_group_key(value, types). A value without a key under
// these types (spi.ErrStaleSchema) is returned as it is: an SQL error would
// lose the kernel's, which groupKeyOf raises for the same value again.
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
	key, err := groupKeyOf(raw, spi.GroupExpr{Kind: spi.GroupExprDataPath, Path: "v", Declared: declared})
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

// groupKeyOf is the kernel's key, in the data dimension g, of the value with
// the JSON text raw. A key's own JSON text has the same key, so it also reads
// a key back.
//
// g.Path has passed validateGroupAndAggregatePaths: it has no subscript, and its
// names need no escaping in JSON.
func groupKeyOf(raw []byte, g spi.GroupExpr) (any, error) {
	doc := make([]byte, 0, len(raw)+2*len(g.Path)+8)
	depth := 0
	for name := range strings.SplitSeq(g.Path, ".") {
		doc = append(append(append(doc, `{"`...), name...), `":`...)
		depth++
	}
	doc = append(doc, raw...)
	for range depth {
		doc = append(doc, '}')
	}
	return spi.GroupKeyValue(g, &spi.Entity{Data: doc})
}

// dateOrderSQL is the sort key, under spi.OrderTemporal, of the value whose
// JSON text value gives: ordered as bytes in the direction desc says, it is
// spi.LessByOrder's order on a field of type t.
func dateOrderSQL(value string, t spi.DataType, desc bool) string {
	return fmt.Sprintf("cyoda_date_order(%s, %d, %t)", value, int(t), desc)
}

// sqlDateOrder is cyoda_date_order(value, type, desc): a BLOB, or NULL for an
// absent value or null. A value that is no date of the type sorts after the
// dates in both directions, so the first byte, which separates the two, is
// turned around with the direction. A date follows as its seconds and its
// nanoseconds, any other value as its text.
func sqlDateOrder(ctx sqlite3.Context, arg ...sqlite3.Value) {
	if arg[0].Type() == sqlite3.NULL {
		return
	}
	v := gjson.Parse(arg[0].Text())
	if v.Type == gjson.Null {
		return
	}
	date, other := byte(0), byte(1)
	if arg[2].Bool() {
		date, other = 1, 0
	}
	if v.Type == gjson.String {
		if tv, ok := spi.ParseTemporalSubtype(v.Str, spi.DataType(arg[1].Int())); ok {
			key := append(make([]byte, 0, 13), date)
			// With the sign bit turned, negative seconds sort first.
			key = binary.BigEndian.AppendUint64(key, uint64(tv.At().Unix())^(1<<63))
			ctx.ResultBlob(binary.BigEndian.AppendUint32(key, uint32(tv.At().Nanosecond())))
			return
		}
	}
	ctx.ResultBlob(append([]byte{other}, v.String()...))
}
