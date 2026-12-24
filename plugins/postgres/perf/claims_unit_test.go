//go:build perf

package perf

import (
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
	if len(keys) != 1 {
		t.Fatalf("keys = %d, want 1", len(keys))
	}
	k := keys[0]
	if len(k.DateTypes) != len(k.Fields) {
		t.Fatalf("DateTypes holds %d sets for %d fields", len(k.DateTypes), len(k.Fields))
	}
	for i, f := range k.Fields {
		want := spi.NewDateTypeSet(profileFields[f].Types...)
		if k.DateTypes[i] == nil || !slices.Equal(k.DateTypes[i], want) {
			t.Errorf("field %s: DateTypes %#v, want %#v", f, k.DateTypes[i], want)
		}
	}
	if !slices.Equal(k.DateTypes[0], spi.DateTypeSet{}) {
		t.Errorf("$.ref is a STRING field: want the empty set, got %#v", k.DateTypes[0])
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
