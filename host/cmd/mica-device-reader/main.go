// Command mica-device-reader reads what the devices of one computer send. mica-node starts it for
// each computer whose devices are on, confined, with its connection as descriptor 3; it takes no
// arguments (docs/architecture/device-driver.md §Who reads the guest's messages).
package main

import (
	"fmt"
	"os"

	"github.com/garamsh/mica/host/internal/devices/confine"
	"github.com/garamsh/mica/host/internal/devices/reader"
)

func main() {
	conn, err := confine.Enter()
	if err == nil {
		err = reader.Serve(conn)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
