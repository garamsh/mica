//go:build !unix

package wire

import (
	"net"
	"os"
)

func sendFiles(net.Conn, []byte, []*os.File) error { return ErrNoDescriptors }

func readWithFiles(raw net.Conn, b []byte) (int, []*os.File, error) {
	n, err := raw.Read(b)
	return n, nil, err
}
