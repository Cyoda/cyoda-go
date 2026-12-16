package entity

import (
	"encoding/json"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

func TestBuildGroupKey_DistinguishesNullFromEmpty(t *testing.T) {
	k1 := buildGroupKey([]any{nil})
	k2 := buildGroupKey([]any{""})
	if k1 == k2 {
		t.Fatalf("null and empty string should encode differently")
	}
}

func TestBuildGroupKey_CollisionAdversarial(t *testing.T) {
	// ["a|b","c"] vs ["a","b|c"] would collide under naive strings.Join.
	k1 := buildGroupKey([]any{"a|b", "c"})
	k2 := buildGroupKey([]any{"a", "b|c"})
	if k1 == k2 {
		t.Fatalf("collision on pipe-separated values")
	}
}

// TestBuildGroupKey_TellsTypesApart: a number, a string, a boolean and null
// are four keys, also where their texts read alike.
func TestBuildGroupKey_TellsTypesApart(t *testing.T) {
	seen := map[string]any{}
	for _, v := range []any{nil, "", "null", true, "true", false, "false", json.Number("5"), "5", json.Number("6")} {
		k := buildGroupKey([]any{v})
		if prev, dup := seen[k]; dup {
			t.Errorf("%#v and %#v have one encoding", prev, v)
		}
		seen[k] = v
	}
}

// TestCompareGroupKey_Order: null, false, true, numbers by value, then
// strings, each dimension by its own declared types; the first dimension that
// differs decides. On a date dimension strings are ordered by time.
func TestCompareGroupKey_Order(t *testing.T) {
	dims := []spi.GroupExpr{
		{Kind: spi.GroupExprDataPath, Path: "a", Declared: []spi.DataType{spi.Integer, spi.Boolean, spi.String}},
		{Kind: spi.GroupExprDataPath, Path: "at", Declared: []spi.DataType{spi.ZonedDateTime}},
	}
	key := func(values ...any) []GroupKeyEntryWire {
		out := make([]GroupKeyEntryWire, len(values))
		for i, v := range values {
			out[i].Value = v
		}
		return out
	}
	const whole, fraction = "2024-06-01T08:00:00Z", "2024-06-01T08:00:00.5Z"
	ordered := [][]GroupKeyEntryWire{
		key(nil, fraction), key(false, fraction), key(true, whole), key(true, fraction),
		key(json.Number("9"), fraction), key(json.Number("10"), whole), key("10", fraction), key("9", whole), key("9", fraction),
	}
	for i, a := range ordered {
		for j, b := range ordered {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got := compareGroupKey(dims, a, b); got != want {
				t.Errorf("compareGroupKey(%v, %v) = %d, want %d", a, b, got, want)
			}
		}
	}
}
