// Package system runs the host's own programs, such as systemctl and mkfs.ext4, for the commands
// that set a host up, behind an interface their tests replace.
package system

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Commands runs a host program to its end.
type Commands interface {
	// Run runs name with args and returns its standard output. A program that cannot be started
	// or exits other than 0 is an error that names it and carries what it wrote to standard error.
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// Exec runs the programs found on PATH.
type Exec struct{}

var _ Commands = Exec{}

// Run runs name with args through os/exec.
func (Exec) Run(ctx context.Context, name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
