package observability

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

// checkOTLPEndpoints refuses collector settings with which telemetry would go in
// plain text although they ask for TLS: its headers can hold an API key. The
// exporters let the URL's scheme decide, and only log a URL they cannot parse or
// a certificate they cannot read and go on without it. So a value that is not an
// http or https URL with a host is refused, and so is an http URL next to an
// INSECURE variable other than true or to any certificate variable, whether its
// file can be read or not.
func checkOTLPEndpoints() error {
	for _, signal := range []string{"", "TRACES_", "METRICS_"} {
		// The error leaves out the URL, which can hold a password.
		key := "OTEL_EXPORTER_OTLP_" + signal + "ENDPOINT"
		value := strings.TrimSpace(os.Getenv(key))
		if value == "" {
			continue
		}
		u, err := url.Parse(value)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("%s is not an http or https URL with a host", key)
		}
	}
	for _, signal := range []string{"TRACES_", "METRICS_"} {
		endpointVar, endpoint := otlpEnv(signal, "ENDPOINT")
		if u, err := url.Parse(endpoint); err != nil || u.Scheme != "http" {
			continue
		}
		for _, name := range []string{"INSECURE", "CERTIFICATE", "CLIENT_CERTIFICATE", "CLIENT_KEY"} {
			tlsVar, value := otlpEnv(signal, name)
			if value == "" || name == "INSECURE" && strings.EqualFold(value, "true") {
				continue
			}
			return fmt.Errorf("%s is an http URL, which is sent in plain text, but %s asks for TLS: write https in the URL, or unset %s",
				endpointVar, tlsVar, tlsVar)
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
