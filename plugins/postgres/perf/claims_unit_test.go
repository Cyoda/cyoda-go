//go:build perf

package perf

import (
	"reflect"
	"slices"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// TestUniqueKeysRecordTheDeclaredDateTypes: the key carries the date types the
// model's schema declares at each key field, as the server records them when
// the key is defined (spi.NewDateTypeSet over the field's declared types).
// $.ref is a STRING field, so its set is empty, not nil.
func TestUniqueKeysRecordTheDeclaredDateTypes(t *testing.T) {
	keys := uniqueKeys(modelSpec{Name: "order", Unique: true})
	want := []spi.UniqueKey{{ID: "ref", Fields: []string{"$.ref"}, DateTypes: []spi.DateTypeSet{{}}}}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys = %#v, want %#v", keys, want)
	}
	if _, err := spi.ComputeClaims(keys, []byte(`{"ref":"ORD-1"}`)); err != nil {
		t.Fatalf("ComputeClaims: %v", err)
	}
}

// TestGeneratorDigestCoversClaimFormat: the claim rows come from
// spi.ComputeClaims, so the digest hashes the claims derived for a fixed
// sample document; a change to the claim tokens changes the digest.
func TestGeneratorDigestCoversClaimFormat(t *testing.T) {
	sample, err := sampleClaims()
	if err != nil {
		t.Fatal(err)
	}
	if len(sample) == 0 {
		t.Fatal("the sample document derives no claims")
	}
	base := digestOf(sample)
	if base != generatorDigest() {
		t.Error("generatorDigest does not hash the sample claims")
	}
	changed := slices.Clone(sample)
	changed[0].Signature += "x"
	if digestOf(changed) == base {
		t.Error("the digest does not change when a claim token changes")
	}
}
