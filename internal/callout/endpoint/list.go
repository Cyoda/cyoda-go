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
	items, err := listItems(data)
	if err != nil {
		return nil, err
	}

	type identity struct {
		tenant spi.TenantID
		name   string
	}
	seen := make(map[identity]bool, len(items))
	entries := make([]Entry, 0, len(items))
	for i, item := range items {
		e, u, err := parseEntry(item)
		if err == nil && seen[identity{e.Tenant, e.Name}] {
			err = errors.New("name: another entry of this tenant has it")
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entryLabel(i, item), err)
		}
		seen[identity{e.Tenant, e.Name}] = true
		entries = append(entries, e)
		if SendsInClear(u) {
			slog.Warn("callout endpoint is reached without TLS: everything on its stream travels in clear, access tokens included",
				"pkg", "callout", "tenantId", string(e.Tenant), "endpoint", e.Name)
		}
	}
	return entries, nil
}

// listItems returns the items of the file's list, not yet read as entries.
// The file is walked node by node because the decoder's own errors name types
// of this program and quote what the file holds.
func listItems(data []byte) ([]*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	// An empty file is io.EOF here and has no endpoints.
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		// Of the parser's errors only this one quotes the file.
		if strings.Contains(err.Error(), "unknown anchor") {
			return nil, errors.New("an alias (a value that begins with *) has no anchor")
		}
		return nil, err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file must hold one YAML document")
	}

	var list *yaml.Node
	if len(doc.Content) == 1 {
		if root := resolve(doc.Content[0]); !isNull(root) {
			if root.Kind != yaml.MappingNode {
				return nil, errors.New("the file must be a mapping with the key endpoints")
			}
			for i := 0; i+1 < len(root.Content); i += 2 {
				switch key := root.Content[i]; {
				case !isName(key):
					return nil, errKeyNotName
				case key.Value != "endpoints":
					return nil, unknownKey(key.Value, root.Content[i+1])
				case list != nil:
					return nil, errors.New("endpoints: given twice")
				}
				list = resolve(root.Content[i+1])
			}
		}
	}
	if list != nil && !isNull(list) && list.Kind != yaml.SequenceNode {
		return nil, errors.New("endpoints: must be a list")
	}
	if list == nil || len(list.Content) == 0 {
		return nil, errors.New("endpoints: must list at least one endpoint")
	}
	return list.Content, nil
}

// resolve follows an alias to the node it stands for.
func resolve(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode {
		return n.Alias
	}
	return n
}

func isNull(n *yaml.Node) bool {
	n = resolve(n)
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null"
}

var errKeyNotName = errors.New("a key is not a name")

// isName reports whether a mapping's key can be the name of something. The
// decoder leaves a null key out.
func isName(key *yaml.Node) bool {
	return key.Kind == yaml.ScalarNode && !isNull(key)
}

// quotable reports whether an error may quote s, a name or a tag. A URL can be
// written in its place, whose user part may hold a password. That part has a
// colon before the password and ends in @; a comma in a password that is not
// quoted can cut the end off.
func quotable(s string) bool {
	return !strings.ContainsAny(s, "@:")
}

// quotableKey reports whether an error may quote a key with this value: it looks
// like the name of a setting and has a value. In {url: https://user:pass,word@host}
// the comma ends the URL, and the rest of the password is a key without a value.
func quotableKey(key string, value *yaml.Node) bool {
	const longest = 32
	return len(key) <= longest && !isNull(value) && !strings.ContainsFunc(key, func(r rune) bool {
		return !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '_' || r == '-')
	})
}

func unknownKey(key string, value *yaml.Node) error {
	if !quotableKey(key, value) {
		return fmt.Errorf("unknown key near line %d", value.Line)
	}
	return fmt.Errorf("%s: unknown key", key)
}

// entryLabel names an entry by its place in the list and, when it has one, its
// name.
func entryLabel(i int, item *yaml.Node) string {
	label := fmt.Sprintf("endpoints[%d]", i)
	n := resolve(item)
	if n.Kind != yaml.MappingNode {
		return label
	}
	for j := 0; j+1 < len(n.Content); j += 2 {
		name := resolve(n.Content[j+1])
		if n.Content[j].Value == "name" && name.Kind == yaml.ScalarNode && !isNull(name) &&
			name.Value != "" && quotable(name.Value) {
			return label + " (" + name.Value + ")"
		}
	}
	return label
}

// entryFields returns the values of an item of the list by their keys.
func entryFields(item *yaml.Node) (map[string]yaml.Node, error) {
	n := resolve(item)
	if n.Kind != yaml.MappingNode {
		return nil, errors.New("must be a mapping of keys to values")
	}
	seen := make(map[string]bool, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, value := n.Content[i], n.Content[i+1]
		switch {
		case !isName(key):
			return nil, errKeyNotName
		case seen[key.Value] && quotableKey(key.Value, value):
			return nil, fmt.Errorf("%s: given twice", key.Value)
		case seen[key.Value]:
			return nil, fmt.Errorf("a key is given twice near line %d", key.Line)
		}
		seen[key.Value] = true
	}
	var fields map[string]yaml.Node
	// The decoder's error quotes the file, so it is not passed on.
	if n.Decode(&fields) != nil {
		return nil, errors.New("not a readable mapping")
	}
	return fields, nil
}

func parseEntry(item *yaml.Node) (Entry, *url.URL, error) {
	fields, err := entryFields(item)
	if err != nil {
		return Entry{}, nil, err
	}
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
		node := fields[key]
		target, ok := targets[key]
		if !ok {
			return Entry{}, nil, unknownKey(key, &node)
		}
		// The decoder's error quotes the value, so it is not passed on.
		if node.Decode(target) != nil {
			return Entry{}, nil, fmt.Errorf("%s: wrong type of value", key)
		}
	}

	// The decoder leaves a null item out of a list.
	if tags, ok := fields["tags"]; ok && slices.ContainsFunc(resolve(&tags).Content, isNull) {
		return Entry{}, nil, errors.New("tags: a tag is empty")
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
		var fault string
		switch {
		case tag == "":
			return Entry{}, nil, errors.New("tags: a tag is empty")
		// A callout names its tags in one text, split at commas and trimmed, so
		// none of them can be like the next two.
		case strings.Contains(tag, ","):
			fault = "contains a comma"
		case strings.TrimSpace(tag) != tag:
			fault = "begins or ends with whitespace"
		case slices.Contains(e.Tags[:i], tag):
			fault = "is listed twice"
		default:
			continue
		}
		if !quotable(tag) {
			return Entry{}, nil, fmt.Errorf("tags: a tag %s", fault)
		}
		return Entry{}, nil, fmt.Errorf("tags: %q %s", tag, fault)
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

// ParseURL parses an endpoint's URL: a lower-case http or https, a lower-case
// host and an optional port from 1 to 65535 that is not the scheme's default,
// and nothing else. No error quotes any part of s, which may hold a password.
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
	// The parser lower-cases the scheme, so look at what was written.
	case !strings.HasPrefix(s, u.Scheme+":"):
		return nil, errors.New("the scheme must be in lower case")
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
	if u.Port() != "" {
		port, err := strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("the port must be from 1 to 65535")
		}
		if port == defaultPort {
			return nil, fmt.Errorf("remove the port %d, the default of %s", defaultPort, u.Scheme)
		}
	}
	return u, nil
}

// SendsInClear reports whether what is sent to u crosses a network unencrypted.
func SendsInClear(u *url.URL) bool {
	return u.Scheme == "http" && !common.IsLoopbackHost(u.Hostname())
}
