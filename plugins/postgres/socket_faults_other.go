//go:build !windows

package postgres

import "syscall"

// The errors of a connection that is gone.
const (
	brokenPipe      = syscall.EPIPE
	connReset       = syscall.ECONNRESET
	connAborted     = syscall.ECONNABORTED
	connTimedOut    = syscall.ETIMEDOUT // the host went away without a reset; TCP keepalive gave up
	hostUnreachable = syscall.EHOSTUNREACH
	netUnreachable  = syscall.ENETUNREACH
	netDown         = syscall.ENETDOWN
)
