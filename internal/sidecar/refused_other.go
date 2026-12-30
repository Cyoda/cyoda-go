//go:build !windows

package sidecar

import "syscall"

// errRefused is the error of a connection that the other end refused.
const errRefused = syscall.ECONNREFUSED
