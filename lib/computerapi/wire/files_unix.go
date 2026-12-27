//go:build unix

package wire

import (
	"io"
	"net"
	"os"
	"syscall"
)

// maxFiles is the most descriptors one read takes.
const maxFiles = 8

func sendFiles(raw net.Conn, frame []byte, files []*os.File) error {
	conn, ok := raw.(*net.UnixConn)
	if !ok {
		return ErrNoDescriptors
	}
	fds := make([]int, len(files))
	for i, f := range files {
		fds[i] = int(f.Fd())
	}
	n, _, err := conn.WriteMsgUnix(frame, syscall.UnixRights(fds...), nil)
	if err != nil || n == len(frame) {
		return err
	}
	_, err = conn.Write(frame[n:])
	return err
}

func readWithFiles(raw net.Conn, b []byte) (int, []*os.File, error) {
	conn, ok := raw.(*net.UnixConn)
	if !ok {
		n, err := raw.Read(b)
		return n, nil, err
	}
	oob := make([]byte, syscall.CmsgSpace(maxFiles*4))
	n, oobn, _, _, err := conn.ReadMsgUnix(b, oob)
	if err != nil {
		return n, nil, err
	}
	var files []*os.File
	if msgs, err := syscall.ParseSocketControlMessage(oob[:oobn]); err == nil {
		for i := range msgs {
			fds, err := syscall.ParseUnixRights(&msgs[i])
			if err != nil {
				continue
			}
			for _, fd := range fds {
				syscall.CloseOnExec(fd)
				files = append(files, os.NewFile(uintptr(fd), "session"))
			}
		}
	}
	if n == 0 {
		return 0, files, io.EOF
	}
	return n, files, nil
}
