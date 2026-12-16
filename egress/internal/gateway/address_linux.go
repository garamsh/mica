package gateway

import "syscall"

// freebind is ListenFreebind's net.ListenConfig.Control: it sets IP_FREEBIND on the socket.
func freebind(_, _ string, rc syscall.RawConn) error {
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(int(fd), syscall.SOL_IP, syscall.IP_FREEBIND, 1)
	}); err != nil {
		return err
	}
	return serr
}
