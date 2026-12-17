package testpg

import (
	"context"
	"fmt"
	"net"
	"net/url"
)

// DSNSource is the part of a testcontainers postgres container that
// ConnectionString needs.
type DSNSource interface {
	ConnectionString(ctx context.Context, args ...string) (string, error)
}

// ConnectionString returns the container's DSN with its host replaced by an IP
// literal. testcontainers reports the host as "localhost", and on macOS the
// system resolver sometimes takes exactly 5s to resolve it (about one lookup in
// 1,800), which is the whole of the plugin's scheduler connection wait and fails
// a claim. The pure-Go resolver answers from /etc/hosts and never stalls, so
// the name is resolved with it, once, here.
func ConnectionString(ctx context.Context, c DSNSource, args ...string) (string, error) {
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
