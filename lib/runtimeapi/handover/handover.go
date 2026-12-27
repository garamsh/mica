// Package handover is the protocol of the Unix socket micad gives open descriptors on, beside the
// runtime API's, which is gRPC and carries none (ADR 0236). A client brings the ticket a call of the
// runtime API answered and gets the one descriptor it stands for.
//
// The client connects and sends the TicketBytes bytes of the ticket. The answer is one byte: zero
// with the descriptor as SCM_RIGHTS, or one for a ticket that is not good, and the connection ends.
package handover

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"
)

// Socket is the path of the socket of the micad whose runtime API is served at the path given.
func Socket(runtimeAPI string) string { return runtimeAPI + ".fd" }

// TicketBytes is the length of a ticket.
const TicketBytes = 32

const (
	given   = 0
	refused = 1
)

// ErrRefused is a ticket that was used, is too old or was never given.
var ErrRefused = errors.New("the ticket is not good")

// Receive brings the ticket to the socket at path and returns the descriptor it stands for, which is
// closed at an exec. The caller closes it.
func Receive(ctx context.Context, path string, ticket []byte) (*os.File, error) {
	if len(ticket) != TicketBytes {
		return nil, fmt.Errorf("a ticket of %d bytes, not %d", len(ticket), TicketBytes)
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	conn := c.(*net.UnixConn)
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	f, err := receive(conn, ticket)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return f, err
}

func receive(conn *net.UnixConn, ticket []byte) (*os.File, error) {
	if _, err := conn.Write(ticket); err != nil {
		return nil, fmt.Errorf("bring the ticket: %w", err)
	}
	answer, oob := make([]byte, 1), make([]byte, syscall.CmsgSpace(4))
	n, oobn, _, _, err := conn.ReadMsgUnix(answer, oob)
	if err != nil {
		return nil, fmt.Errorf("read the answer to the ticket: %w", err)
	}
	var fds []int
	messages, err := syscall.ParseSocketControlMessage(oob[:oobn])
	for _, m := range messages {
		if got, rerr := syscall.ParseUnixRights(&m); rerr == nil {
			fds = append(fds, got...)
		}
	}
	switch {
	case err == nil && n == 1 && answer[0] == given && len(fds) == 1:
		return os.NewFile(uintptr(fds[0]), "handed over"), nil
	case err == nil && n == 1 && answer[0] == refused && len(fds) == 0:
		return nil, ErrRefused
	}
	for _, fd := range fds {
		_ = syscall.Close(fd)
	}
	return nil, fmt.Errorf("the answer to the ticket has %d bytes and %d descriptors", n, len(fds))
}

// Give answers a client with the descriptor of f, which stays the caller's.
func Give(conn *net.UnixConn, f *os.File) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var werr error
	if err := raw.Control(func(fd uintptr) {
		_, _, werr = conn.WriteMsgUnix([]byte{given}, syscall.UnixRights(int(fd)), nil)
	}); err != nil {
		return err
	}
	return werr
}

// Refuse answers a client whose ticket is not good.
func Refuse(conn *net.UnixConn) error {
	_, err := conn.Write([]byte{refused})
	return err
}
