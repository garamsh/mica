package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// int80 makes a system call of 32-bit x86, which any x86-64 program can.
func int80(nr uint32) int32

func init() {
	// getpid by its x32 number.
	tries["x32"] = func(string) string { return call(unix.SYS_GETPID | 0x40000000) }
	// 11, which the filter allows as munmap, is execve of 32-bit x86. It is given no path, so it runs
	// nothing.
	tries["int80"] = func(string) string { return fmt.Sprintf("ok %d", int80(11)) }
}
