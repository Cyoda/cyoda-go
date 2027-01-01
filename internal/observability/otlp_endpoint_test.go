package observability

import (
	"strings"
	"testing"
)

// An http URL is plain text whatever the INSECURE variables say, so a setting
// that asks for TLS with one is refused: the headers can hold an API key.
func TestCheckOTLPEndpoints(t *testing.T) {
	const ep, ins = "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_INSECURE"
	const tep, tins = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_INSECURE"
	const mep, mins = "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_INSECURE"
	for _, tc := range []struct {
		name    string
		env     map[string]string
		refused string // the variables the error names, in order; "" for accepted
	}{
		{"nothing set", nil, ""},
		{"http alone", map[string]string{ep: "http://c:4318"}, ""},
		{"http, insecure", map[string]string{ep: "http://c:4318", ins: "TRUE"}, ""},
		{"http, TLS asked for", map[string]string{ep: "http://c:4318", ins: "false"}, ep + " " + ins},
		{"scheme in capitals", map[string]string{ep: "HTTP://c:4318", ins: "0"}, ep + " " + ins},
		{"https, TLS asked for", map[string]string{ep: "https://c:4318", ins: "false"}, ""},
		{"no scheme that decides", map[string]string{ep: "c:4318", ins: "false"}, ""},
		{"traces variable", map[string]string{ep: "http://c:4318", tins: "false"}, ep + " " + tins},
		{"metrics variable", map[string]string{ep: "http://c:4318", mins: "no"}, ep + " " + mins},
		{"traces URL", map[string]string{ep: "https://c:4318", tep: "http://t:4318", ins: "false"}, tep + " " + ins},
		{"metrics URL", map[string]string{mep: "http://m:4318", ins: "false"}, mep + " " + ins},
		{"both signals override", map[string]string{ep: "http://c:4318", ins: "false", tins: "true", mins: "true"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{ep, ins, tep, tins, mep, mins} {
				t.Setenv(k, tc.env[k])
			}
			err := checkOTLPEndpoints()
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted, want a refusal")
			}
			for _, name := range strings.Fields(tc.refused) {
				if !strings.Contains(err.Error(), name+" ") {
					t.Errorf("error %q does not name %s", err, name)
				}
			}
			if strings.Contains(err.Error(), "4318") {
				t.Errorf("error %q repeats the URL, which can hold a password", err)
			}
		})
	}
}
