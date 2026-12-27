package main

import "golang.org/x/sys/unix"

func init() {
	// getpid by its x32 number.
	tries["x32"] = func(string) string { return call(unix.SYS_GETPID | 0x40000000) }
}
