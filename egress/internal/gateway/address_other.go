//go:build !linux

package gateway

import "syscall"

// freebind is ListenFreebind's net.ListenConfig.Control on an OS with no IP_FREEBIND: it sets
// nothing.
func freebind(_, _ string, _ syscall.RawConn) error { return nil }
