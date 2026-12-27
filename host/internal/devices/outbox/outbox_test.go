package outbox_test

import (
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/garamsh/mica/host/internal/devices/outbox"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

func TestOutbox_EndsWhenAMessageWasNotReadInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		raw, peer := net.Pipe()
		reads := wire.NewConn(peer, 1<<10)
		var sent []string
		o := outbox.New(wire.NewConn(raw, 1<<10), raw, 5*time.Second, 1<<20, func(m proto.Message, done bool) {
			s := m.(*wrapperspb.StringValue).GetValue()
			if done {
				s += " sent"
			}
			sent = append(sent, s)
		})
		for _, s := range []string{"a", "b", "c"} {
			require.NoError(t, o.Put(wrapperspb.String(s)))
		}
		assert.Equal(t, 3*outbox.Cost(wrapperspb.String("a")), o.Queued())
		began, end := time.Now(), make(chan error, 1)
		go func() { end <- o.Run(nil) }()
		for range 2 {
			time.Sleep(2 * time.Second)
			_, err := reads.Receive(&wrapperspb.StringValue{})
			require.NoError(t, err)
		}
		require.ErrorIs(t, <-end, outbox.ErrSlow)
		assert.Equal(t, 5*time.Second, time.Since(began), "it is counted from when a message was put here")
		assert.Equal(t, []string{"a", "a sent", "b", "b sent", "c"}, sent)
	})
}

func TestOutbox_ClosesTheFilesItDoesNotSend(t *testing.T) {
	file := func() *os.File {
		f, err := os.Open(os.DevNull)
		require.NoError(t, err)
		return f
	}
	closed := func(f *os.File) {
		t.Helper()
		_, err := f.Stat()
		assert.ErrorIs(t, err, os.ErrClosed)
	}
	raw, _ := net.Pipe()
	m := wrapperspb.String("a")
	o := outbox.New(wire.NewConn(raw, 1<<10), raw, time.Minute, outbox.Cost(m), nil)
	waits, above, late := file(), file(), file()
	require.NoError(t, o.Put(m, waits))
	require.ErrorIs(t, o.Put(m, above), outbox.ErrSlow)
	closed(above)
	require.NoError(t, raw.Close())
	require.Error(t, o.Run(nil))
	closed(waits)
	require.NoError(t, o.Put(m, late), "the connection ended for another reason")
	closed(late)
}
