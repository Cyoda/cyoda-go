package common

import (
	"net/netip"
	"strings"
)

// IsLoopbackHost reports whether host, a name or an address without a port and
// without brackets, is localhost or a loopback address.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}
