package postgres

import (
	"context"
	"net"
	"net/url"
	"testing"
)

type fakeDSNContainer struct{ dsn string }

func (f fakeDSNContainer) ConnectionString(context.Context, ...string) (string, error) {
	return f.dsn, nil
}

func TestTestConnectionString_HostIsAnIPLiteral(t *testing.T) {
	got, err := testConnectionString(context.Background(),
		fakeDSNContainer{"postgres://u:p@localhost:49153/db?sslmode=disable"}, "sslmode=disable")
	if err != nil {
		t.Fatalf("testConnectionString: %v", err)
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
