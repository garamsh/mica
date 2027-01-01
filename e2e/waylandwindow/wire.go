package waylandwindow

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
)

// object is the number of an object of the connection. The compositor's first is the display.
type object = uint32

const display object = 1

// fixed is a number with 8 bits after the point, as the protocol has coordinates.
type fixed int32

// message is one event of the compositor, whose arguments are read in their order.
type message struct {
	object object
	event  uint16
	data   []byte
}

func (m *message) uint32() uint32 {
	if len(m.data) < 4 {
		return 0
	}
	n := binary.NativeEndian.Uint32(m.data)
	m.data = m.data[4:]
	return n
}

func (m *message) int32() int32 { return int32(m.uint32()) }

func (m *message) fixed() fixed { return fixed(m.int32()) }

// array reads bytes, which end at a multiple of four.
func (m *message) array() []byte {
	length := int(m.uint32())
	padded := (length + 3) &^ 3
	if length < 0 || padded > len(m.data) {
		m.data = nil
		return nil
	}
	got := m.data[:length]
	m.data = m.data[padded:]
	return got
}

func (m *message) string() string {
	got := m.array()
	if len(got) == 0 {
		return ""
	}
	return string(got[:len(got)-1])
}

// request encodes one request: numbers, a string or a fixed as they are, and a file beside the bytes.
func request(of object, number uint16, arguments ...any) (data, files []byte, err error) {
	data = make([]byte, 8)
	put := func(n uint32) { data = binary.NativeEndian.AppendUint32(data, n) }
	for _, argument := range arguments {
		switch a := argument.(type) {
		case uint32:
			put(a)
		case int:
			put(uint32(int32(a)))
		case string:
			put(uint32(len(a) + 1))
			data = append(data, a...)
			data = append(data, make([]byte, 4-len(a)%4)...)
		case syscall.RawConn:
			if err := a.Control(func(fd uintptr) { files = append(files, syscall.UnixRights(int(fd))...) }); err != nil {
				return nil, nil, err
			}
		default:
			return nil, nil, fmt.Errorf("an argument of type %T", argument)
		}
	}
	binary.NativeEndian.PutUint32(data, of)
	binary.NativeEndian.PutUint32(data[4:], uint32(len(data))<<16|uint32(number))
	return data, files, nil
}

// connection reads the compositor's messages, and the files that come with them, which the messages
// name in their order.
type connection struct {
	socket *net.UnixConn
	unread []byte
	files  []int
}

func (c *connection) receive() (*message, error) {
	for {
		if len(c.unread) >= 8 {
			head := binary.NativeEndian.Uint32(c.unread[4:])
			size := int(head >> 16)
			if size < 8 {
				return nil, fmt.Errorf("a message of %d bytes", size)
			}
			if len(c.unread) >= size {
				m := &message{object: binary.NativeEndian.Uint32(c.unread), event: uint16(head), data: c.unread[8:size:size]}
				c.unread = c.unread[size:]
				return m, nil
			}
		}
		data, beside := make([]byte, 4096), make([]byte, 4096)
		n, besides, _, _, err := c.socket.ReadMsgUnix(data, beside)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, io.EOF
		}
		c.unread = append(c.unread, data[:n]...)
		messages, err := syscall.ParseSocketControlMessage(beside[:besides])
		if err != nil {
			return nil, err
		}
		for _, m := range messages {
			files, err := syscall.ParseUnixRights(&m)
			if err != nil {
				return nil, err
			}
			c.files = append(c.files, files...)
		}
	}
}

// file takes the file of the message that was read last.
func (c *connection) file() (int, error) {
	if len(c.files) == 0 {
		return 0, errors.New("the file of a message is missing")
	}
	file := c.files[0]
	c.files = c.files[1:]
	return file, nil
}
