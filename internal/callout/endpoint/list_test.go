package endpoint_test

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cyoda/cyoda-go/internal/callout/endpoint"
)

func writeList(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "endpoints.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

// entryYAML is one complete entry; replace swaps one of its lines.
func entryYAML(replace ...string) string {
	doc := "endpoints:\n" +
		"  - name: orders\n" +
		"    tenant: acme\n" +
		"    tags: [orders, billing]\n" +
		"    url: https://orders-cnode.example.com\n" +
		"    login: google\n"
	if len(replace) == 2 {
		doc = strings.Replace(doc, replace[0], replace[1], 1)
	}
	return doc
}

func TestLoad_Valid(t *testing.T) {
	got, err := endpoint.Load(writeList(t, `endpoints:
  - name: orders            # shown to clients as the member id
    tenant: acme
    tags: [orders, billing]
    url: https://orders-cnode.example.com
    login: google           # google | none
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []endpoint.Entry{{
		Name:   "orders",
		Tenant: "acme",
		Tags:   []string{"orders", "billing"},
		URL:    "https://orders-cnode.example.com",
		Login:  endpoint.LoginGoogle,
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load = %+v, want %+v", got, want)
	}
}

func TestLoad_SameNameInTwoTenants(t *testing.T) {
	second := strings.TrimPrefix(entryYAML("tenant: acme", "tenant: other"), "endpoints:\n")
	got, err := endpoint.Load(writeList(t, entryYAML()+second))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("got %d entries, want 2", len(got))
	}
}

func TestLoad_Refuses(t *testing.T) {
	second := strings.TrimPrefix(entryYAML(), "endpoints:\n")
	cases := []struct {
		name    string
		content string
		want    []string
	}{
		{"not YAML", "endpoints: [", []string{"yaml"}},
		{"empty file", "", []string{"endpoints"}},
		{"empty endpoints", "endpoints: []\n", []string{"endpoints"}},
		{"unknown top-level key", entryYAML() + "extra: 1\n", []string{"extra"}},
		{"second document", entryYAML() + "---\n" + entryYAML(), []string{"document"}},
		{"unknown key", entryYAML() + "    weight: 2\n", []string{"endpoints[0] (orders)", "weight"}},
		{"duplicate key", entryYAML() + "    login: none\n", []string{"login"}},
		{"wrong type", entryYAML("tags: [orders, billing]", "tags: orders"), []string{"endpoints[0] (orders)", "tags"}},
		{"unknown login", entryYAML("login: google", "login: basic"), []string{"endpoints[0] (orders)", "login"}},
		{"missing name", entryYAML("name: orders", "name:"), []string{"endpoints[0]", "name"}},
		{"missing tenant", entryYAML("    tenant: acme\n", ""), []string{"endpoints[0] (orders)", "tenant"}},
		{"missing tags", entryYAML("    tags: [orders, billing]\n", ""), []string{"endpoints[0] (orders)", "tags"}},
		{"missing url", entryYAML("    url: https://orders-cnode.example.com\n", ""), []string{"endpoints[0] (orders)", "url"}},
		{"missing login", entryYAML("    login: google\n", ""), []string{"endpoints[0] (orders)", "login"}},
		{"empty tags", entryYAML("[orders, billing]", "[]"), []string{"endpoints[0] (orders)", "tags"}},
		{"empty tag", entryYAML("[orders, billing]", `[orders, ""]`), []string{"endpoints[0] (orders)", "tags"}},
		{"duplicate tag", entryYAML("[orders, billing]", "[orders, orders]"), []string{"endpoints[0] (orders)", "tags"}},
		{"invalid tenant id", entryYAML("tenant: acme", "tenant: a/b"), []string{"endpoints[0] (orders)", "tenant"}},
		{"reserved tenant id", entryYAML("tenant: acme", "tenant: system"), []string{"endpoints[0] (orders)", "tenant"}},
		{"invalid url", entryYAML("example.com", "example.com/"), []string{"endpoints[0] (orders)", "url"}},
		{"same tenant and name", entryYAML() + second, []string{"endpoints[1] (orders)", "name"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := endpoint.Load(writeList(t, tc.content))
			if err == nil {
				t.Fatalf("accepted: %+v", got)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not name %q", err, w)
				}
			}
		})
	}
}

func TestLoad_RefusesUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	for name, path := range map[string]string{
		"missing":     filepath.Join(dir, "absent.yaml"),
		"a directory": dir,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := endpoint.Load(path); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestLoad_WarnsOnClearTextToAnotherHost(t *testing.T) {
	cases := []struct {
		url  string
		warn bool
	}{
		{"http://cnode.example.com", true},
		{"http://10.0.0.5:8090", true},
		{"http://127.0.0.1:8090", false},
		{"http://localhost:8090", false},
		{"http://[::1]:8090", false},
		{"https://cnode.example.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.url, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			doc := entryYAML("url: https://orders-cnode.example.com", "url: "+tc.url)
			if _, err := endpoint.Load(writeList(t, doc)); err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := strings.Contains(logs.String(), "level=WARN"); got != tc.warn {
				t.Errorf("WARN logged = %v, want %v; log: %s", got, tc.warn, logs.String())
			}
		})
	}
}

func TestParseURL(t *testing.T) {
	for _, s := range []string{
		"https://a.example.com",
		"https://a.example.com:8443",
		"https://a.example.com:80",
		"http://a.example.com:443",
		"http://127.0.0.1:8090",
		"http://[::1]:8090",
	} {
		u, err := endpoint.ParseURL(s)
		if err != nil {
			t.Errorf("ParseURL(%q): %v", s, err)
		} else if u.String() != s {
			t.Errorf("ParseURL(%q) = %q", s, u)
		}
	}

	for _, s := range []string{
		"",
		"a.example.com",
		"ftp://a",
		"https:a.example.com",
		"https://",
		"https://:8090",
		"https://a.example.com/",
		"https://a.example.com/path",
		"https://a.example.com:443",
		"http://a.example.com:80",
		"https://a.example.com:",
		"https://a.example.com:port",
		"https://u:p@a.example.com",
		"https://@a.example.com",
		"https://A.example.com",
		"https://a.example.com?x=1",
		"https://a.example.com?",
		"https://a.example.com#f",
		"https://a.example.com#",
	} {
		if u, err := endpoint.ParseURL(s); err == nil {
			t.Errorf("ParseURL(%q) accepted as %q", s, u)
		}
	}

	_, err := endpoint.ParseURL("https://a.example.com/")
	if err == nil || !strings.Contains(err.Error(), "remove the trailing slash") {
		t.Errorf("trailing slash error = %v, want it to say to remove it", err)
	}

	for _, s := range []string{
		"https://svcuser:hunter2@a.example.com",
		"https://svcuser:hunter2@a.example.com:port",
		"https://svcuser:hunter2%zz@a.example.com",
		"svcuser:hunter2@a.example.com",
	} {
		_, err := endpoint.ParseURL(s)
		if err == nil {
			t.Errorf("ParseURL(%q) accepted", s)
			continue
		}
		if strings.Contains(err.Error(), "svcuser") || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("ParseURL(%q) error repeats the user part: %v", s, err)
		}
	}
}
