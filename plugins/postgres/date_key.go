package postgres

import (
	"fmt"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	spi "github.com/cyoda/cyoda-go-spi"
)

// nanosPerSecond is 10^9.
var nanosPerSecond = big.NewInt(int64(time.Second))

// dateKeyOperand is the date key of at, as cyoda_date_key gives it for a
// stored value whose instant (spi.TemporalValue.At) is at: the nanoseconds
// since 1970-01-01T00:00:00Z, seconds·10^9 + nanoseconds. The years 0000 to
// 9999 do not fit an int64 of nanoseconds, so the key is a numeric.
func dateKeyOperand(at time.Time) *big.Int {
	key := new(big.Int).Mul(big.NewInt(at.Unix()), nanosPerSecond)
	return key.Add(key, big.NewInt(int64(at.Nanosecond())))
}

// dateKeyArg is the date key of at as a numeric argument of a statement.
func dateKeyArg(at time.Time) pgtype.Numeric {
	return pgtype.Numeric{Int: dateKeyOperand(at), Valid: true}
}

// dateKeySQL is the date key of the stored value valueExpr (jsonb) as a value
// of the date or time type t: NULL for anything else. The type is written as
// a literal, never bound: an index on the key names the literal, and only an
// identical expression matches it.
func dateKeySQL(valueExpr string, t spi.DataType) string {
	return fmt.Sprintf("cyoda_date_key(%s, '%s')", valueExpr, t)
}

// numberOrderSQL is the numeric sort key of the stored value valueExpr
// (jsonb): the kernel's spi.NumberSortValue for a JSON number, NULL for
// anything else.
func numberOrderSQL(valueExpr string) string {
	return "cyoda_number_order(" + valueExpr + ")"
}
