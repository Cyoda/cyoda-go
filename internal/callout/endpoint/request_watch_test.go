package endpoint

import "testing"

func TestRequestWatch(t *testing.T) {
	frame := func(kind byte, size int) string {
		return string([]byte{byte(size >> 16), byte(size >> 8), byte(size), kind, 0, 0, 0, 0, 1}) + string(make([]byte, size))
	}
	const preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	opening := preface + frame(4, 18) + frame(8, 4) + frame(4, 0)
	for name, tc := range map[string]struct {
		sent string
		want bool
	}{
		"nothing":               {"", false},
		"opening":               {opening, false},
		"a large other frame":   {opening + frame(0, 70_000), false},
		"request":               {opening + frame(1, 30), true},
		"request after another": {opening + frame(6, 8) + frame(1, 0), true},
	} {
		for _, step := range []int{1, 7, 1 << 20} {
			var w requestWatch
			got := false
			for p := []byte(tc.sent); len(p) > 0; {
				n := min(step, len(p))
				got = w.sees(p[:n]) || got
				p = p[n:]
			}
			if got != tc.want {
				t.Errorf("%s in pieces of %d: sees = %v, want %v", name, step, got, tc.want)
			}
		}
	}
}
