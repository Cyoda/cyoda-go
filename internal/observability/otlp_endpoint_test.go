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
	const ca, tca = "OTEL_EXPORTER_OTLP_CERTIFICATE", "OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE"
	const cert, mkey = "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE", "OTEL_EXPORTER_OTLP_METRICS_CLIENT_KEY"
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
		// The exporter finds no host in these, or would not speak HTTP.
		{"no scheme", map[string]string{ep: "c:4318"}, ep},
		{"no scheme, no port", map[string]string{ep: "collector.example.com"}, ep},
		{"no host", map[string]string{ep: "https://"}, ep},
		{"a port alone is this machine", map[string]string{ep: "http://:4318"}, ""},
		{"another scheme", map[string]string{mep: "unix:///run/c.sock"}, mep},
		{"traces variable", map[string]string{ep: "http://c:4318", tins: "false"}, ep + " " + tins},
		{"metrics variable", map[string]string{ep: "http://c:4318", mins: "no"}, ep + " " + mins},
		{"traces URL", map[string]string{ep: "https://c:4318", tep: "http://t:4318", ins: "false"}, tep + " " + ins},
		{"metrics URL", map[string]string{mep: "http://m:4318", ins: "false"}, mep + " " + ins},
		// The exporter drops a URL it cannot parse and uses the next one.
		{"URL that does not parse", map[string]string{ep: "https://c:43 18"}, ep},
		{"traces URL that does not parse", map[string]string{ep: "http://c:4318", tep: "https://t:43 18", mep: "https://m:4318", ins: "false"}, tep},
		{"unused URL that does not parse", map[string]string{ep: "https://c:43 18", tep: "https://t:4318", mep: "https://m:4318"}, ep},
		// The exporter drops a certificate it cannot read, and the URL stays http.
		{"http, CA", map[string]string{ep: "http://c:4318", ca: "/missing/ca.pem"}, ep + " " + ca},
		{"http, CA for traces", map[string]string{ep: "http://c:4318", tca: "/missing/ca.pem"}, ep + " " + tca},
		{"http, client certificate", map[string]string{ep: "http://c:4318", cert: "/missing/c.pem", ins: "true"}, ep + " " + cert},
		{"http, client key for metrics", map[string]string{ep: "http://c:4318", mkey: "/missing/k.pem"}, ep + " " + mkey},
		{"https, CA", map[string]string{ep: "https://c:4318", ca: "/missing/ca.pem"}, ""},
		{"both signals override", map[string]string{ep: "http://c:4318", ins: "false", tins: "true", mins: "true"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{ep, ins, tep, tins, mep, mins, ca, tca, cert, mkey} {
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
			if strings.Contains(err.Error(), "43") {
				t.Errorf("error %q repeats the URL, which can hold a password", err)
			}
		})
	}
}
