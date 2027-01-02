//go:build !linux

package driverfake

import "os"

func openSlots(path string, _ int) (slots, error) { return os.OpenFile(path, os.O_RDWR, 0) }
