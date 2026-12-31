package common

import (
	"net/netip"
	"strings"
)

// IsLoopbackHost reports whether host, a name or an address without a port and
// without brackets, is localhost or a loopback address.
func IsLoopbackHost(host string) bool {
	const name = "localhost"
	// EqualFold also takes some letters outside ASCII for ASCII ones. Each has
	// more bytes than the letter it stands for.
	if len(host) == len(name) && strings.EqualFold(host, name) {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}
