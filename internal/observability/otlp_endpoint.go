package observability

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

// checkOTLPEndpoints refuses an http collector URL next to an INSECURE variable
// that asks for TLS. The exporters let the URL's scheme decide, so telemetry and
// its headers, which can hold an API key, would go in plain text.
func checkOTLPEndpoints() error {
	for _, signal := range []string{"TRACES_", "METRICS_"} {
		endpointVar, endpoint := otlpEnv(signal, "ENDPOINT")
		insecureVar, insecure := otlpEnv(signal, "INSECURE")
		if insecure == "" || strings.EqualFold(insecure, "true") {
			continue
		}
		if u, err := url.Parse(endpoint); err == nil && u.Scheme == "http" {
			return fmt.Errorf("%s is an http URL, which is sent in plain text, but %s asks for TLS: write https in the URL, or unset %s",
				endpointVar, insecureVar, insecureVar)
		}
	}
	return nil
}

// otlpEnv returns the OTLP variable that holds for a signal and its value: the
// signal's own one if it is set, else the general one.
func otlpEnv(signal, name string) (key, value string) {
	key = "OTEL_EXPORTER_OTLP_" + signal + name
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return key, v
	}
	key = "OTEL_EXPORTER_OTLP_" + name
	return key, strings.TrimSpace(os.Getenv(key))
}
