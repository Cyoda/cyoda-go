package postgres

import (
	"context"
	"fmt"
	"net"
	"net/url"
)

// testDSNSource is the part of a testcontainers postgres container that
// testConnectionString needs.
type testDSNSource interface {
	ConnectionString(ctx context.Context, args ...string) (string, error)
}

// testConnectionString returns the container's DSN with its host replaced by an
// IP literal. testcontainers reports the host as "localhost", and on macOS the
// system resolver sometimes takes exactly 5s to resolve it, which is the whole
// of the scheduler pool's connection wait and fails a claim. The pure-Go
// resolver answers from /etc/hosts and never stalls. This module cannot import
// the root module's internal/testpg, so the helper is restated here; keep the
// two in step.
func testConnectionString(ctx context.Context, c testDSNSource, args ...string) (string, error) {
	dsn, err := c.ConnectionString(ctx, args...)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse the container's DSN: %w", err)
	}
	host := u.Hostname()
	if net.ParseIP(host) == nil {
		ips, err := (&net.Resolver{PreferGo: true}).LookupIPAddr(ctx, host)
		if err != nil {
			return "", fmt.Errorf("resolve the container host %q: %w", host, err)
		}
		if len(ips) == 0 {
			return "", fmt.Errorf("resolve the container host %q: no address", host)
		}
		ip := ips[0].IP
		for _, a := range ips {
			if a.IP.To4() != nil {
				ip = a.IP
				break
			}
		}
		u.Host = net.JoinHostPort(ip.String(), u.Port())
	}
	return u.String(), nil
}
