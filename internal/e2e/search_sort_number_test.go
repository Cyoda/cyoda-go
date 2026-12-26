package e2e_test

// search_sort_number_test.go — a numeric sort over the full HTTP stack orders
// a number by the float64 it stands for: beyond float64's range as ±Inf, below
// it as 0, and a long literal as float64's nearest value. The cross-backend
// parity scenario is RunSearchSortDataNumericBeyondFloat (e2e/parity).

import (
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// TestSearch_SortNumbersBeyondFloat64: 1e400 sorts as +Inf, -1e400 as -Inf and
// 1e-400 as 0, where it ties with a stored 0 and the entity id decides; a tie
// keeps id order in both directions. From 2^1024 − 2^970 a number sorts as
// +Inf and just below as the largest float64; up to 2^-1075 in magnitude as 0
// and just above as the smallest subnormal; a 54-digit literal on either side
// of the midpoint between 1 and the next float64 sorts as its nearest float64;
// and 2.5 written with 100,000 zeros after the point sorts as 2.5.
func TestSearch_SortNumbersBeyondFloat64(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	const model = "e2e-search-sort-numbers-beyond-float64"
	ids := setupBoundaryModel(t, model, boundaryWorkflowJSON,
		`{"n":1e400}`, `{"n":-1e400}`, `{"n":1e-400}`, `{"n":0}`, `{"n":5}`)
	plusInf, minusInf, tiny, zero, five := ids[0], ids[1], ids[2], ids[3], ids[4]
	// A tie on the sort key takes entity id order in both directions.
	zeros := sortedIDs(tiny, zero)
	assertSortedRaw(t, model, "n:asc", minusInf, zeros[0], zeros[1], five, plusInf)
	assertSortedRaw(t, model, "n:desc", plusInf, five, zeros[0], zeros[1], minusInf)

	two := big.NewInt(2)
	edge := new(big.Int).Sub(new(big.Int).Exp(two, big.NewInt(1024), nil), new(big.Int).Exp(two, big.NewInt(970), nil))
	inf := edge.String()
	maxFloat := new(big.Int).Sub(edge, big.NewInt(1)).String()
	// 2^-1075 has exactly 1075 digits after the point.
	zeroEdge := new(big.Float).SetMantExp(big.NewFloat(1), -1075).Text('f', 1075)

	const edgeModel = "e2e-search-sort-numbers-float-edges"
	e := setupBoundaryModel(t, edgeModel, boundaryWorkflowJSON,
		`{"m":`+inf+`}`,
		`{"m":-`+inf+`}`,
		`{"m":`+maxFloat+`}`,
		`{"m":-`+maxFloat+`}`,
		`{"m":`+zeroEdge+`}`,
		`{"m":-`+zeroEdge+`}`,
		`{"m":0}`,
		`{"m":`+zeroEdge+`1}`,
		`{"m":1}`,
		`{"m":1.00000000000000011102230246251565404236316680908203124}`,
		`{"m":1.00000000000000011102230246251565404236316680908203126}`,
		`{"m":0.`+strings.Repeat("0", 100000)+`25e100001}`)
	eInf, eNegInf, eMax, eNegMax := e[0], e[1], e[2], e[3]
	zeroTie := sortedIDs(e[4], e[5], e[6])
	minSubnormal := e[7]
	oneTie := sortedIDs(e[8], e[9])
	oneAboveMid, twoAndAHalf := e[10], e[11]
	assertSortedRaw(t, edgeModel, "m:asc", slices.Concat(
		[]string{eNegInf, eNegMax}, zeroTie, []string{minSubnormal}, oneTie,
		[]string{oneAboveMid, twoAndAHalf, eMax, eInf})...)
	assertSortedRaw(t, edgeModel, "m:desc", slices.Concat(
		[]string{eInf, eMax, twoAndAHalf, oneAboveMid}, oneTie, []string{minSubnormal}, zeroTie,
		[]string{eNegMax, eNegInf})...)
}

// assertSortedRaw runs a match-all direct search sorted by sortKey and asserts
// that it answers 200 with exactly want, in that order. The documents are not
// decoded: a number beyond float64 is not a Go float64.
func assertSortedRaw(t *testing.T, model, sortKey string, want ...string) {
	t.Helper()
	q := url.Values{}
	q.Add("sort", sortKey)
	status, body := searchDirectRaw(t, model, 1, matchAllCond, "?"+q.Encode())
	if status != http.StatusOK {
		t.Errorf("sort %s: status %d, want 200; body: %.300s", sortKey, status, body)
		return
	}
	if got := ndjsonIDs(t, body); !slices.Equal(got, want) {
		t.Errorf("sort %s: got ids %v, want %v", sortKey, got, want)
	}
}
