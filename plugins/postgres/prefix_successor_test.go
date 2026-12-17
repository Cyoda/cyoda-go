package postgres

import "testing"

// TestPrefixSuccessor: the successor of a prefix is the first text after every
// text that starts with it, in code-point order.
func TestPrefixSuccessor(t *testing.T) {
	for _, tc := range []struct {
		prefix, want string
		ok           bool
	}{
		{"a", "b", true},
		{"ab", "ac", true},
		{"п", "р", true},
		{"¿", "À", true},
		{"\x7f", "\u0080", true},
		{"퟿", "", true}, // the surrogates are not code points of any text
		{"￿", "\U00010000", true},
		{"a\U0010FFFF", "b", true},
		{"a\U0010FFFF\U0010FFFF", "b", true},
		{"\U0010FFFF", "", false},
		{"\U0010FFFF\U0010FFFF", "", false},
		{"", "", false},
	} {
		got, ok := prefixSuccessor(tc.prefix)
		if got != tc.want || ok != tc.ok {
			t.Errorf("prefixSuccessor(%+q) = %+q, %t, want %+q, %t", tc.prefix, got, ok, tc.want, tc.ok)
		}
	}
}
