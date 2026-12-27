//go:build perf

package perf

import "testing"

func TestExplicitCountGiven(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"none", []string{"perf.test", "-test.run=^TestPerf$", "-test.timeout=0s"}, false},
		{"count 1", []string{"perf.test", "-test.count=1"}, true},
		{"count 2", []string{"perf.test", "-test.run=x", "-test.count=2"}, true},
		{"two-token form", []string{"perf.test", "-test.count", "1"}, true},
		{"double dash", []string{"perf.test", "--test.count=1"}, true},
		{"similar flag", []string{"perf.test", "-test.counter=1"}, false},
	} {
		if got := explicitCountGiven(tc.args); got != tc.want {
			t.Errorf("%s: explicitCountGiven(%v) = %v, want %v", tc.name, tc.args, got, tc.want)
		}
	}
}
