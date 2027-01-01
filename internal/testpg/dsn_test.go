package testpg_test

import (
	"context"
	"net"
	"net/url"
	"testing"

	"github.com/cyoda/cyoda-go/internal/testpg"
)

type fakeContainer struct{ dsn string }

func (f fakeContainer) ConnectionString(context.Context, ...string) (string, error) {
	return f.dsn, nil
}

// A fixture DSN names the database by IP: the system resolver on macOS
// sometimes takes exactly 5s to resolve "localhost", which is the whole of the
// scheduler pool's connection wait.
func TestConnectionString_HostIsAnIPLiteral(t *testing.T) {
	got, err := testpg.ConnectionString(context.Background(),
		fakeContainer{"postgres://u:p@localhost:49153/db?sslmode=disable"}, "sslmode=disable")
	if err != nil {
		t.Fatalf("ConnectionString: %v", err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse %q: %v", got, err)
	}
	if net.ParseIP(u.Hostname()) == nil {
		t.Fatalf("host %q is not an IP literal (dsn %q)", u.Hostname(), got)
	}
	if u.Port() != "49153" || u.User.String() != "u:p" || u.Path != "/db" || u.RawQuery != "sslmode=disable" {
		t.Fatalf("the rest of the DSN changed: %q", got)
	}
}
