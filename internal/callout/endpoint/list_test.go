package endpoint_test

import (
	"bytes"
	"log/slog"
	"net/url"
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
		{"unknown key without a value", entryYAML() + "    weight:\n", []string{"endpoints[0] (orders)", "unknown key near line 7"}},
		{"unknown top-level key without a value", entryYAML() + "extra:\n", []string{"unknown key near line 7"}},
		{"key without a value given twice", entryYAML() + "    weight:\n    weight:\n", []string{"endpoints[0] (orders)", "a key is given twice near line 8"}},
		{"alias of nothing", entryYAML("name: orders", "name: *orders"), []string{"alias"}},
		{"duplicate key", entryYAML() + "    login: none\n", []string{"endpoints[0] (orders)", "login: given twice"}},
		{"entry not a mapping", entryYAML() + "  - orders\n", []string{"endpoints[1]:", "mapping"}},
		{"null entry", entryYAML() + "  - ~\n", []string{"endpoints[1]:", "mapping"}},
		{"key not a name", entryYAML() + "    [a]: 1\n", []string{"endpoints[0] (orders)", "key"}},
		{"null key", entryYAML() + "    ~: 2\n", []string{"endpoints[0] (orders)", "a key is not a name"}},
		{"top-level key not a name", entryYAML() + "[a]: 1\n", []string{"a key is not a name"}},
		{"null top-level key", entryYAML() + "~: 1\n", []string{"a key is not a name"}},
		{"file not a mapping", "- a\n", []string{"mapping", "endpoints"}},
		{"endpoints not a list", "endpoints: 1\n", []string{"endpoints: must be a list"}},
		{"duplicate top-level key", entryYAML() + "endpoints: []\n", []string{"endpoints: given twice"}},
		{"null tag", entryYAML("[orders, billing]", "[orders, ~]"), []string{"endpoints[0] (orders)", "tags"}},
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
		{"comma in a tag", entryYAML("[orders, billing]", `[orders, "billing,refunds"]`), []string{"endpoints[0] (orders)", "tags", `"billing,refunds" contains a comma`}},
		{"tag begins with a space", entryYAML("[orders, billing]", `[orders, " billing"]`), []string{"endpoints[0] (orders)", "tags", `" billing" begins or ends with whitespace`}},
		{"tag ends with a tab", entryYAML("[orders, billing]", `[orders, "billing\t"]`), []string{"endpoints[0] (orders)", "tags", `"billing\t" begins or ends with whitespace`}},
		{"tag of a space", entryYAML("[orders, billing]", `[orders, " "]`), []string{"endpoints[0] (orders)", "tags", "begins or ends with whitespace"}},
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
			// The decoder's own messages name types of this program.
			for _, leak := range []string{"!!", "map[", "struct", "yaml.Node"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("error %q holds %q", err, leak)
				}
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not name %q", err, w)
				}
			}
		})
	}
}

// A URL can be written where a key, a name or a tag belongs, so none of those
// is quoted when it could hold a URL's user part.
func TestLoad_RefusalQuotesNoUserPart(t *testing.T) {
	const secret = "https://svcuser:hunter2@a.example.com"
	for name, content := range map[string]string{
		"top-level key":     entryYAML() + `"` + secret + `": 1` + "\n",
		"entry key":         entryYAML() + `    "` + secret + `": 1` + "\n",
		"duplicated key":    entryYAML() + `    "` + secret + `": 1` + "\n" + `    "` + secret + `": 2` + "\n",
		"no space in flow":  "endpoints:\n  - {url:" + secret + "}\n",
		"name":              entryYAML("name: orders", "name: "+secret) + "    weight: 2\n",
		"duplicated tag":    entryYAML("[orders, billing]", "["+secret+", "+secret+"]"),
		"entry is a scalar": "endpoints:\n  - " + secret + "\n",
		"file is a scalar":  secret + "\n",
		"endpoints scalar":  "endpoints: " + secret + "\n",
		"wrong type":        entryYAML("tags: [orders, billing]", "tags: "+secret),
		// Unquoted in a flow collection, a comma in the password ends the URL.
		"comma in url":         "endpoints:\n  - {name: orders, url: https://svcuser:x,hunter2,y@a.example.com}\n",
		"comma in url, twice":  "endpoints:\n  - {url: https://svcuser:x,hunter2,hunter2,y@a.example.com}\n",
		"comma, odd character": "endpoints:\n  - {url: https://svcuser:x,hunter2$: 1}\n",
		"comma, long":          "endpoints:\n  - {url: https://svcuser:x,hunter2" + strings.Repeat("a", 60) + ": 1}\n",
		"comma at the top":     "{url: https://svcuser:x,hunter2,y@a.example.com}\n",
		"comma in name":        "endpoints:\n  - {name: https://svcuser:hunter2,x@a.example.com}\n",
		"comma in tag":         entryYAML("[orders, billing]", "[https://svcuser:hunter2,x@a, https://svcuser:hunter2,x@a]"),
		"comma in quoted tag":  entryYAML("[orders, billing]", `["https://svcuser:hunter2,x@a"]`),
		"space before a tag":   entryYAML("[orders, billing]", `[" https://svcuser:hunter2@a"]`),
		"comma, then a star":   "endpoints:\n  - {url: https://svcuser:x,*hunter2}\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := endpoint.Load(writeList(t, content))
			if err == nil {
				t.Fatalf("accepted: %+v", got)
			}
			if strings.Contains(err.Error(), "svcuser") || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("error repeats the user part: %v", err)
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
			if tc.warn && !strings.Contains(logs.String(), "everything on its stream travels in clear, access tokens included") {
				t.Errorf("the WARN does not say what is exposed: %s", logs.String())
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
		"https://a.example.com:1",
		"https://a.example.com:65535",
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
		"https://a.example.com:0",
		"https://a.example.com:65536",
		"https://a.example.com:99999999999999999999",
		"HTTPS://a.example.com",
		"Http://a.example.com",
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

func TestSendsInClear(t *testing.T) {
	for address, want := range map[string]bool{
		"http://node.example":       true,
		"http://10.0.0.1:8090":      true,
		"http://[fd00::1]:8090":     true,
		"https://node.example":      false,
		"http://localhost:8090":     false,
		"http://LOCALHOST:8090":     false,
		"http://127.0.0.1:8090":     false,
		"http://[::1]:8090":         false,
		"http://127.0.0.1.evil.com": true,
	} {
		u, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		if got := endpoint.SendsInClear(u); got != want {
			t.Errorf("SendsInClear(%s) = %v, want %v", address, got, want)
		}
	}
}
