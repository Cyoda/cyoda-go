package postgres

import "syscall"

// The errors of a connection that is gone. They are Winsock's own:
// syscall.ECONNRESET and the like are invented values on Windows, which no call
// returns.
const (
	brokenPipe      = syscall.Errno(10058) // WSAESHUTDOWN, its nearest to EPIPE
	connReset       = syscall.Errno(10054) // WSAECONNRESET
	connAborted     = syscall.Errno(10053) // WSAECONNABORTED
	connTimedOut    = syscall.Errno(10060) // WSAETIMEDOUT: the host went away without a reset; TCP keepalive gave up
	hostUnreachable = syscall.Errno(10065) // WSAEHOSTUNREACH
	netUnreachable  = syscall.Errno(10051) // WSAENETUNREACH
	netDown         = syscall.Errno(10050) // WSAENETDOWN
)
