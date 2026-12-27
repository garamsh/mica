package main

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/driverfake"
)

// vsock is a connection the net package has no type of.
type vsock struct{ *os.File }

func (vsock) LocalAddr() net.Addr  { return nil }
func (vsock) RemoteAddr() net.Addr { return nil }

func monitor(port string) {
	number, err := strconv.ParseUint(port, 10, 32)
	exitOn(err)
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	exitOn(err)
	exitOn(unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: uint32(number)}))
	exitOn(unix.Listen(fd, 8))
	d := driverfake.New(driverfake.Options{Kind: computerapi.CapabilityMonitor})
	d.Change() // The first picture has something painted too.
	go func() {
		for range time.Tick(200 * time.Millisecond) {
			d.Change()
		}
	}()
	fmt.Println("monitor", port)
	for {
		conn, from, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if err == unix.EINTR || err == unix.ECONNABORTED {
			continue
		}
		exitOn(err)
		if vm, ok := from.(*unix.SockaddrVM); !ok || vm.CID != unix.VMADDR_CID_HOST {
			_ = unix.Close(conn)
			continue
		}
		go d.Handle(vsock{os.NewFile(uintptr(conn), "vsock")})
	}
}

func exitOn(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
