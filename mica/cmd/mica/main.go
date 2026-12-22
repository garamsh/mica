// Command mvmctl is the operator's tool: it generates a cluster's certificate authority, each
// Node's user-data and an operator's client certificate.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/garamsh/mvmd/mvmctl/internal/command"
)

func main() {
	if err := command.Run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "mvmctl:", err)
		var exit *command.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.Code)
		}
		os.Exit(1)
	}
}
