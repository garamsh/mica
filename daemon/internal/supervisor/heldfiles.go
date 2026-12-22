package supervisor

import (
	"fmt"

	"golang.org/x/sys/unix"
)

const (
	firstHeldFD = 3
	// heldFDs is where the held files are moved to, above every descriptor the
	// supervisor passes its children by number.
	heldFDs = 64
)

// keepOpen keeps n files micad passed open here and in every process started
// from here, the VMM among them: a claim's lock is then held until the last
// process that can write its disk has ended (ADR 0221). The supervisor alone
// would not do, since the kernel closes its files before it ends the rest of
// its PID namespace.
func keepOpen(n int) error {
	for fd := firstHeldFD; fd < firstHeldFD+n; fd++ {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD, heldFDs); err != nil {
			return fmt.Errorf("keep the file passed as descriptor %d open: %w", fd, err)
		}
		if err := unix.Close(fd); err != nil {
			return fmt.Errorf("move the file passed as descriptor %d: %w", fd, err)
		}
	}
	return nil
}
