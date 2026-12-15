package entity

import (
	"testing"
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
