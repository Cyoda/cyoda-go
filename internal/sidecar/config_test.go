package sidecar

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setEnv sets the settings of env and no other, on top of the required ones.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	all := map[string]string{
		"CYODA_SIDECAR_APP_URL":            "http://127.0.0.1:8080/callouts?v=1",
		"CYODA_SIDECAR_CYODA_URL":          "https://cyoda.example/api",
		"CYODA_SIDECAR_CYODA_GRPC_URL":     "",
		"CYODA_SIDECAR_AUDIENCE":           testAudience,
		"CYODA_SIDECAR_TENANT_ID":          testTenant,
		"CYODA_SIDECAR_CLIENT_ID":          "",
		"CYODA_SIDECAR_CLIENT_SECRET":      "",
		"CYODA_SIDECAR_CLIENT_SECRET_FILE": "",
		"CYODA_SIDECAR_BIND_ADDRESS":       "",
		"CYODA_SIDECAR_PORT":               "",
		"CYODA_SIDECAR_CALLBACK_PORT":      "",
		"CYODA_SIDECAR_CALLER_CHECK":       "",
	}
	for name, value := range env {
		if _, known := all[name]; !known {
			t.Fatalf("unknown setting %s", name)
		}
		all[name] = value
	}
	for name, value := range all {
		t.Setenv(name, value)
	}
}

func secretFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(testSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigFromEnv(t *testing.T) {
	defaults := Config{
		AppURL: "http://127.0.0.1:8080/callouts?v=1", CyodaURL: "https://cyoda.example/api",
		Audience: testAudience, TenantID: testTenant, CallerCheck: "token",
		BindAddress: "127.0.0.1", Port: 8090, CallbackPort: 8091,
	}
	with := func(change func(*Config)) Config {
		c := defaults
		change(&c)
		return c
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want Config
	}{
		{"defaults", nil, defaults},
		{"everything set", map[string]string{
			"CYODA_SIDECAR_CYODA_GRPC_URL": "http://grpc.example:9090",
			"CYODA_SIDECAR_CLIENT_ID":      "client a",
			"CYODA_SIDECAR_CLIENT_SECRET":  testSecret,
			"CYODA_SIDECAR_BIND_ADDRESS":   "0.0.0.0",
			"CYODA_SIDECAR_PORT":           "7001",
			"CYODA_SIDECAR_CALLBACK_PORT":  "7002",
		}, with(func(c *Config) {
			c.CyodaGRPCURL, c.ClientID, c.ClientSecret = "http://grpc.example:9090", "client a", testSecret
			c.BindAddress, c.Port, c.CallbackPort = "0.0.0.0", 7001, 7002
		})},
		{"secret from a file", map[string]string{
			"CYODA_SIDECAR_CLIENT_ID":          "client a",
			"CYODA_SIDECAR_CLIENT_SECRET_FILE": secretFile(t),
		}, with(func(c *Config) { c.ClientID, c.ClientSecret = "client a", testSecret })},
		{"no caller check", map[string]string{
			"CYODA_SIDECAR_CALLER_CHECK": "none",
			"CYODA_SIDECAR_AUDIENCE":     "",
		}, with(func(c *Config) { c.CallerCheck, c.Audience = "none", "" })},
		{"both ports chosen by the system", map[string]string{
			"CYODA_SIDECAR_PORT":          "0",
			"CYODA_SIDECAR_CALLBACK_PORT": "0",
		}, with(func(c *Config) { c.Port, c.CallbackPort = 0, 0 })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			got, err := ConfigFromEnv()
			if err != nil || got != tc.want {
				t.Errorf("ConfigFromEnv = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestConfigFromEnv_Refuses(t *testing.T) {
	const (
		appURL   = "CYODA_SIDECAR_APP_URL"
		cyodaURL = "CYODA_SIDECAR_CYODA_URL"
		grpcURL  = "CYODA_SIDECAR_CYODA_GRPC_URL"
		audience = "CYODA_SIDECAR_AUDIENCE"
		tenant   = "CYODA_SIDECAR_TENANT_ID"
		id       = "CYODA_SIDECAR_CLIENT_ID"
		secret   = "CYODA_SIDECAR_CLIENT_SECRET"
		port     = "CYODA_SIDECAR_PORT"
		callback = "CYODA_SIDECAR_CALLBACK_PORT"
		check    = "CYODA_SIDECAR_CALLER_CHECK"
	)
	for _, tc := range []struct {
		name string
		env  map[string]string
		// The error names each of these.
		names []string
	}{
		{"no application", map[string]string{appURL: ""}, []string{appURL}},
		{"no cyoda", map[string]string{cyodaURL: ""}, []string{cyodaURL}},
		{"no audience", map[string]string{audience: ""}, []string{audience}},
		{"no tenant", map[string]string{tenant: ""}, []string{tenant}},
		{"no tenant without a caller check", map[string]string{tenant: "", check: "none"}, []string{tenant}},
		{"application without a scheme", map[string]string{appURL: "127.0.0.1:8080"}, []string{appURL}},
		{"cyoda without a scheme", map[string]string{cyodaURL: "cyoda.example"}, []string{cyodaURL}},
		{"cyoda by another scheme", map[string]string{cyodaURL: "ftp://cyoda.example"}, []string{cyodaURL}},
		{"cyoda without a host", map[string]string{cyodaURL: "https:///api"}, []string{cyodaURL}},
		{"cyoda with a user", map[string]string{cyodaURL: "https://u:hidden@cyoda.example"}, []string{cyodaURL}},
		{"cyoda not a URL", map[string]string{cyodaURL: "https://u:hidden@cyoda.example/%zz"}, []string{cyodaURL}},
		{"cyoda with a query", map[string]string{cyodaURL: "https://cyoda.example/api?k=hidden"}, []string{cyodaURL}},
		{"cyoda with an empty query", map[string]string{cyodaURL: "https://cyoda.example/api?"}, []string{cyodaURL}},
		{"cyoda with a fragment", map[string]string{cyodaURL: "https://cyoda.example/api#hidden"}, []string{cyodaURL}},
		{"cyoda with port 0", map[string]string{cyodaURL: "https://cyoda.example:0"}, []string{cyodaURL}},
		{"cyoda with a port too high", map[string]string{cyodaURL: "https://cyoda.example:65536"}, []string{cyodaURL}},
		{"gRPC without a scheme", map[string]string{grpcURL: "cyoda.example:9090"}, []string{grpcURL}},
		{"gRPC with a path", map[string]string{grpcURL: "https://cyoda.example/api"}, []string{grpcURL}},
		{"audience with a trailing slash", map[string]string{audience: testAudience + "/"}, []string{audience, "slash"}},
		{"audience with the default port", map[string]string{audience: testAudience + ":443"}, []string{audience, "443"}},
		{"invalid tenant", map[string]string{tenant: "a/b"}, []string{tenant}},
		{"reserved tenant", map[string]string{tenant: "system"}, []string{tenant}},
		{"id without secret", map[string]string{id: "c"}, []string{id, secret}},
		{"secret without id", map[string]string{secret: "hidden"}, []string{id, secret}},
		{"secret file missing", map[string]string{id: "c", secret + "_FILE": "/does/not/exist"}, []string{secret + "_FILE"}},
		{"unknown caller check", map[string]string{check: "off"}, []string{check, "token", "none"}},
		{"client without a caller check", map[string]string{check: "none", id: "c", secret: "hidden"}, []string{check, id, secret, "every caller"}},
		{"client without a caller check, on every address", map[string]string{check: "none", id: "c", secret: "hidden", "CYODA_SIDECAR_BIND_ADDRESS": "0.0.0.0"}, []string{check, id, secret, "every caller"}},
		{"port not a number", map[string]string{port: "http"}, []string{port}},
		{"port too high", map[string]string{port: "65536"}, []string{port}},
		{"callback port negative", map[string]string{callback: "-1"}, []string{callback}},
		{"equal ports", map[string]string{port: "8091"}, []string{port, callback}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			_, err := ConfigFromEnv()
			if err == nil {
				t.Fatal("the settings were accepted")
			}
			for _, name := range tc.names {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error = %q, want it to name %s", err, name)
				}
			}
			if strings.Contains(err.Error(), "hidden") {
				t.Errorf("error = %q repeats what may be a secret", err)
			}
		})
	}
}
