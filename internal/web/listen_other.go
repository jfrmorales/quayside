//go:build !linux

package web

import "syscall"

// freebind is a no-op where IP_FREEBIND does not exist: the address must
// exist when the server starts.
func freebind(string, string, syscall.RawConn) error { return nil }
