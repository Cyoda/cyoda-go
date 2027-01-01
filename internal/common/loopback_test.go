package common

import "testing"

func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost":          true,
		"LOCALHOST":          true,
		"localho\u017ft":     false, // a long s, which case folding makes an s
		"127.0.0.1":          true,
		"127.1.2.3":          true,
		"::1":                true,
		"0:0:0:0:0:0:0:1":    true,
		"::ffff:127.0.0.1":   true,
		"":                   false,
		"0.0.0.0":            false,
		"::":                 false,
		"10.0.0.1":           false,
		"localhost.evil.com": false,
		"127.0.0.1.evil.com": false,
	} {
		if got := IsLoopbackHost(host); got != want {
			t.Errorf("IsLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}
