package main

import (
	"os"

	"github.com/garamsh/mica/daemon/internal/supervisor"
)

func main() {
	os.Exit(supervisor.Main(os.Args[1:], os.Stderr))
}
