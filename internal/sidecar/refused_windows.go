package sidecar

import "syscall"

// errRefused is WSAECONNREFUSED, the error of a connection that the other end
// refused. syscall.ECONNREFUSED is an invented value on Windows, which no call
// returns.
const errRefused = syscall.Errno(10061)
