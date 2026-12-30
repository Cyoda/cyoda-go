//go:build !windows

package common

import "syscall"

// The errors of a connection that could not be made.
const (
	// ConnRefused: the other end refused it.
	ConnRefused = syscall.ECONNREFUSED
	// HostUnreachable: there is no way to the host.
	HostUnreachable = syscall.EHOSTUNREACH
	// NetUnreachable: there is no way to its network.
	NetUnreachable = syscall.ENETUNREACH
)
