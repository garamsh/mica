package main

import (
	"os"

	"github.com/garamsh/mica/daemon/internal/app"
)

func main() {
	os.Exit(app.Main(os.Args[1:], os.Stderr))
}
