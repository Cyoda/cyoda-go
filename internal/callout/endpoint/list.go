// Package endpoint holds the compute-node endpoints an operator lists for a
// node to call.
package endpoint

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
	"gopkg.in/yaml.v3"

	"github.com/cyoda/cyoda-go/internal/common"
)

// The logins an entry may name.
const (
	// LoginGoogle sends a Google-signed ID token for the endpoint's URL.
	LoginGoogle = "google"
	// LoginNone sends no login.
	LoginNone = "none"
)

// Entry is one endpoint of the operator's list.
type Entry struct {
	// Name is shown to clients as the member id; it is unique within a tenant.
	Name   string
	Tenant spi.TenantID
	Tags   []string
	// URL is a URL ParseURL accepts.
	URL   string
	Login string
}

// Load reads the operator's list. It refuses the whole list on any fault.
func Load(path string) ([]Entry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read callout endpoints file: %w", err)
	}
	entries, err := parseList(data)
	if err != nil {
		return nil, fmt.Errorf("invalid callout endpoints file %s: %w", path, err)
	}
	return entries, nil
}

func parseList(data []byte) ([]Entry, error) {
	// An entry is decoded key by key, so that a fault names its entry and key.
	var doc struct {
		Endpoints []map[string]yaml.Node `yaml:"endpoints"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	// An empty file is io.EOF here and has no endpoints.
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file must hold one YAML document")
	}
	if len(doc.Endpoints) == 0 {
		return nil, errors.New("endpoints: must list at least one endpoint")
	}

	type identity struct {
		tenant spi.TenantID
		name   string
	}
	seen := make(map[identity]bool, len(doc.Endpoints))
	entries := make([]Entry, 0, len(doc.Endpoints))
	for i, fields := range doc.Endpoints {
		e, u, err := parseEntry(fields)
		if err == nil && seen[identity{e.Tenant, e.Name}] {
			err = errors.New("name: another entry of this tenant has it")
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entryLabel(i, fields), err)
		}
		seen[identity{e.Tenant, e.Name}] = true
		entries = append(entries, e)
		if sendsInClear(u) {
			slog.Warn("callout endpoint is reached without TLS: entity data travels in clear",
				"pkg", "callout", "tenantId", string(e.Tenant), "endpoint", e.Name)
		}
	}
	return entries, nil
}

// entryLabel names an entry by its place in the list and, when it has one, its
// name.
func entryLabel(i int, fields map[string]yaml.Node) string {
	label := fmt.Sprintf("endpoints[%d]", i)
	if n, ok := fields["name"]; ok && n.Kind == yaml.ScalarNode && n.Value != "" {
		label += " (" + n.Value + ")"
	}
	return label
}

func parseEntry(fields map[string]yaml.Node) (Entry, *url.URL, error) {
	var e Entry
	targets := map[string]any{
		"name":   &e.Name,
		"tenant": &e.Tenant,
		"tags":   &e.Tags,
		"url":    &e.URL,
		"login":  &e.Login,
	}
	// Sorted, so that an entry with several faults always reports the same one.
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		target, ok := targets[key]
		if !ok {
			return Entry{}, nil, fmt.Errorf("%s: unknown key", key)
		}
		node := fields[key]
		// The decoder's error quotes the value, so it is not passed on.
		if node.Decode(target) != nil {
			return Entry{}, nil, fmt.Errorf("%s: wrong type of value", key)
		}
	}

	for _, f := range []struct {
		key     string
		missing bool
	}{
		{"name", e.Name == ""},
		{"tenant", e.Tenant == ""},
		{"tags", len(e.Tags) == 0},
		{"url", e.URL == ""},
		{"login", e.Login == ""},
	} {
		if f.missing {
			return Entry{}, nil, fmt.Errorf("%s: missing or empty", f.key)
		}
	}

	if err := common.ValidateAPITenantID(e.Tenant); err != nil {
		return Entry{}, nil, fmt.Errorf("tenant: %w", err)
	}
	for i, tag := range e.Tags {
		if tag == "" {
			return Entry{}, nil, errors.New("tags: a tag is empty")
		}
		if slices.Contains(e.Tags[:i], tag) {
			return Entry{}, nil, fmt.Errorf("tags: %q is listed twice", tag)
		}
	}
	u, err := ParseURL(e.URL)
	if err != nil {
		return Entry{}, nil, fmt.Errorf("url: %w", err)
	}
	if e.Login != LoginGoogle && e.Login != LoginNone {
		return Entry{}, nil, fmt.Errorf("login: must be %s or %s", LoginGoogle, LoginNone)
	}
	return e, u, nil
}

// ParseURL parses an endpoint's URL: http or https, a lower-case host and an
// optional port that is not the scheme's default, and nothing else. No error
// quotes any part of s, which may hold a password.
func ParseURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		// The parser's error quotes the whole of s.
		return nil, errors.New("not a valid URL")
	}
	var defaultPort int
	switch u.Scheme {
	case "http":
		defaultPort = 80
	case "https":
		defaultPort = 443
	default:
		return nil, errors.New("the scheme must be http or https")
	}
	switch {
	case u.User != nil:
		return nil, errors.New("a user is not allowed")
	case u.Hostname() == "":
		return nil, errors.New("a host is required")
	case u.Path == "/":
		return nil, errors.New("a path is not allowed: remove the trailing slash")
	case u.Path != "":
		return nil, errors.New("a path is not allowed")
	case u.RawQuery != "" || u.ForceQuery:
		return nil, errors.New("a query is not allowed")
	// The parser drops an empty fragment, so look for its mark.
	case strings.Contains(s, "#"):
		return nil, errors.New("a fragment is not allowed")
	case u.Hostname() != strings.ToLower(u.Hostname()):
		return nil, errors.New("the host must be in lower case")
	case strings.HasSuffix(u.Host, ":"):
		return nil, errors.New("the port is empty")
	}
	if port, err := strconv.Atoi(u.Port()); err == nil && port == defaultPort {
		return nil, fmt.Errorf("remove the port %d, the default of %s", defaultPort, u.Scheme)
	}
	return u, nil
}

// sendsInClear reports whether what is sent to u crosses a network unencrypted.
func sendsInClear(u *url.URL) bool {
	if u.Scheme != "http" || u.Hostname() == "localhost" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip == nil || !ip.IsLoopback()
}
