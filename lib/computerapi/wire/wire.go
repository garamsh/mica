// Package wire carries the messages of a session of the Computer contract over its two bindings,
// a WebSocket and a Unix socket, and those of the Driver contract, whose framing is the Unix
// socket's. docs/architecture/computer.md states both.
package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
)

// The most bytes one message may hold on each connection.
const (
	MaxControl = 1 << 20
	MaxMedia   = 16 << 20
	MaxDriver  = 1 << 20
)

// ErrProtocol is what a peer's message that breaks the framing or is no protobuf message gives. The
// connection is closed.
var ErrProtocol = errors.New("the peer broke the protocol")

// ErrNoDescriptors is what a Send with files gives on a connection that cannot carry them.
var ErrNoDescriptors = errors.New("the connection carries no descriptors")

// Conn is a connection of protobuf messages. One goroutine may receive while others send.
type Conn struct {
	sending sync.Mutex
	max     int
	ws      *websocket.Conn
	raw     net.Conn
	// early holds what was read of raw before the upgrade ended.
	early io.Reader
}

// NewConn answers a connection of messages of at most limit bytes over raw, each its length in four
// bytes, the highest first, and the message.
func NewConn(raw net.Conn, limit int) *Conn {
	return &Conn{raw: raw, max: limit, early: bytes.NewReader(nil)}
}

// Binding is the protocol a connection's messages go over.
type Binding int

// The bindings.
const (
	BindingUnix Binding = iota + 1
	BindingWebSocket
)

// Binding answers which binding c is of.
func (c *Conn) Binding() Binding {
	if c.ws != nil {
		return BindingWebSocket
	}
	return BindingUnix
}

// Send sends m, and with it the descriptors of files, which stay the caller's.
func (c *Conn) Send(m proto.Message, files ...*os.File) error {
	data, err := proto.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode the message: %w", err)
	}
	return c.SendBytes(data, files...)
}

// SendBytes sends data as one message, whatever it holds.
func (c *Conn) SendBytes(data []byte, files ...*os.File) error {
	c.sending.Lock()
	defer c.sending.Unlock()
	if c.ws != nil {
		if len(files) > 0 {
			return ErrNoDescriptors
		}
		return c.ws.Write(context.Background(), websocket.MessageBinary, data)
	}
	frame := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(data)), uint32(len(data)))
	frame = append(frame, data...)
	if len(files) > 0 {
		return sendFiles(c.raw, frame, files)
	}
	_, err := c.raw.Write(frame)
	return err
}

// Receive reads the next message into m and answers the descriptors that came with it, which are
// the caller's to close. It closes the connection when the peer broke the protocol.
func (c *Conn) Receive(m proto.Message) ([]*os.File, error) {
	data, files, err := c.receive()
	if err == nil {
		if uerr := proto.Unmarshal(data, m); uerr != nil {
			err = fmt.Errorf("%w: %v", ErrProtocol, uerr)
		}
	}
	if err != nil {
		for _, f := range files {
			_ = f.Close()
		}
		if errors.Is(err, ErrProtocol) {
			c.abort()
		}
		return nil, err
	}
	return files, nil
}

func (c *Conn) receive() ([]byte, []*os.File, error) {
	if c.ws != nil {
		kind, data, err := c.ws.Read(context.Background())
		switch {
		case errors.Is(err, websocket.ErrMessageTooBig):
			return nil, nil, fmt.Errorf("%w: a message above %d bytes", ErrProtocol, c.max)
		case err != nil:
			return nil, nil, err
		case kind != websocket.MessageBinary:
			return nil, nil, fmt.Errorf("%w: a text message", ErrProtocol)
		}
		return data, nil, nil
	}
	var head [4]byte
	files, err := c.readHead(head[:])
	if err != nil {
		return nil, files, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if uint64(n) > uint64(c.max) {
		return nil, files, fmt.Errorf("%w: a message of %d bytes, above %d", ErrProtocol, n, c.max)
	}
	// The buffer grows with what arrives, so a length alone takes no memory.
	var body bytes.Buffer
	if _, err := io.CopyN(&body, io.MultiReader(c.early, c.raw), int64(n)); err != nil {
		return nil, files, cutShort(err)
	}
	return body.Bytes(), files, nil
}

// readHead fills head, taking the descriptors that come with its bytes.
func (c *Conn) readHead(head []byte) ([]*os.File, error) {
	n, _ := io.ReadFull(c.early, head)
	var files []*os.File
	for n < len(head) {
		m, got, err := readWithFiles(c.raw, head[n:])
		files = append(files, got...)
		n += m
		if err != nil {
			if n > 0 {
				err = cutShort(err)
			}
			return files, err
		}
	}
	return files, nil
}

func cutShort(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (c *Conn) abort() {
	if c.ws != nil {
		_ = c.ws.Close(websocket.StatusProtocolError, "protocol")
		return
	}
	_ = c.raw.Close()
}

// Close ends the connection; a Receive or Send under way fails.
func (c *Conn) Close() error {
	if c.ws != nil {
		return c.ws.CloseNow()
	}
	return c.raw.Close()
}
