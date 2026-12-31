package common

import "syscall"

// The errors of a connection that could not be made. They are Winsock's own:
// syscall.ECONNREFUSED and the like are invented values on Windows, which no
// call returns.
const (
	// ConnRefused is WSAECONNREFUSED: the other end refused it.
	ConnRefused = syscall.Errno(10061)
	// HostUnreachable is WSAEHOSTUNREACH: there is no way to the host.
	HostUnreachable = syscall.Errno(10065)
	// NetUnreachable is WSAENETUNREACH: there is no way to its network.
	NetUnreachable = syscall.Errno(10051)
)
