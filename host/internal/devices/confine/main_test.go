package confine_test

import (
	"fmt"
	"io"
	"os"
	"testing"

	"github.com/garamsh/mica/host/internal/devices/confine"
	"github.com/garamsh/mica/host/internal/devices/confine/confinetest"
)

// holderEnv makes the test binary a program that starts a reader and waits to be killed.
const holderEnv = "MICA_CONFINE_HOLDER"

const readerUser = 4242

func TestMain(m *testing.M) {
	if program := os.Getenv(holderEnv); program != "" {
		hold(program)
	}
	confinetest.Main(m, map[string]string{"probe": "./testdata/probe"})
}

// hold starts a reader that ignores the end of its connection, says its number and waits.
func hold(program string) {
	fail := func(err error) {
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
	}
	s, err := confine.New(confine.Config{Program: program, Cgroup: confinetest.Cgroup(), MemoryBytes: confinetest.MemoryBytes, Users: confinetest.Users})
	fail(err)
	p, err := s.Start("held", 64<<20)
	fail(err)
	_, err = fmt.Fprintln(p.Conn, "deaf")
	fail(err)
	_, err = io.ReadFull(p.Conn, make([]byte, 3))
	fail(err)
	fmt.Println("pid", p.PID())
	select {}
}
