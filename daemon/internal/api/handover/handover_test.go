package handover_test

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/api/handover"
	client "github.com/garamsh/mica/lib/runtimeapi/handover"
)

// served returns a Desk that answers on a socket, and the socket's path.
func served(t *testing.T) (*handover.Desk, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ho")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	l, err := net.Listen("unix", path)
	require.NoError(t, err)
	d := handover.New()
	var serving sync.WaitGroup
	serving.Go(func() { d.Serve(l) })
	t.Cleanup(func() {
		require.NoError(t, l.Close())
		serving.Wait()
		d.Close()
	})
	return d, path
}

// pipe returns a pipe's two ends. A read of the first ends once every copy of the second is closed.
func pipe(t *testing.T) (r, w *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	return r, w
}

func TestDesk_GivesTheDescriptorForItsTicketOnce(t *testing.T) {
	d, path := served(t)
	r, w := pipe(t)
	_, other := pipe(t)
	ticket, err := d.Offer("m", w)
	require.NoError(t, err)
	_, err = d.Offer("m", other)
	require.NoError(t, err)

	got, err := client.Receive(context.Background(), path, ticket)
	require.NoError(t, err)
	_, err = got.WriteString("through")
	require.NoError(t, err)
	require.NoError(t, got.Close())
	raw, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, "through", string(raw), "the offered pipe, of which micad keeps no copy")

	_, err = client.Receive(context.Background(), path, ticket)
	assert.ErrorIs(t, err, client.ErrRefused, "a second time")
	_, err = client.Receive(context.Background(), path, make([]byte, client.TicketBytes))
	assert.ErrorIs(t, err, client.ErrRefused, "a ticket nobody was given")
	_, err = client.Receive(context.Background(), path, ticket[:8])
	assert.ErrorContains(t, err, "8 bytes")
}

func TestDesk_OneOfManyWhoBringATicketGetsTheDescriptor(t *testing.T) {
	d, path := served(t)
	_, w := pipe(t)
	ticket, err := d.Offer("m", w)
	require.NoError(t, err)

	var got atomic.Int32
	var all sync.WaitGroup
	for range 20 {
		all.Go(func() {
			f, err := client.Receive(context.Background(), path, ticket)
			if err == nil {
				got.Add(1)
				_ = f.Close()
				return
			}
			assert.ErrorIs(t, err, client.ErrRefused)
		})
	}
	all.Wait()
	assert.Equal(t, int32(1), got.Load())
}

func TestDesk_ClosesWhatNobodyFetchesInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := handover.New()
		r, w := pipe(t)
		_, err := d.Offer("m", w)
		require.NoError(t, err)

		time.Sleep(10*time.Second - time.Millisecond)
		synctest.Wait()
		_, err = w.Stat()
		require.NoError(t, err, "control: it is held until then")
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		_, err = w.Stat()
		require.ErrorIs(t, err, os.ErrClosed)
		_, err = r.Stat()
		require.NoError(t, err)
	})
}

func TestDesk_HoldsABoundedNumberAndNoneOnceClosed(t *testing.T) {
	d, path := served(t)
	refused := func(owner, why string) {
		t.Helper()
		_, over := pipe(t)
		_, err := d.Offer(owner, over)
		require.ErrorIs(t, err, handover.ErrTooMany, why)
		_, err = over.Stat()
		require.ErrorIs(t, err, os.ErrClosed, "a refused one is not leaked")
	}
	var last *os.File
	var ticket []byte
	for machine := range 8 {
		owner := string(rune('a' + machine))
		for range 32 {
			_, last = pipe(t)
			var err error
			ticket, err = d.Offer(owner, last)
			require.NoError(t, err, "a Machine at its bound leaves room for the others")
		}
		refused(owner, "a Machine past its own bound")
	}
	refused("another", "past the bound of all")

	f, err := client.Receive(context.Background(), path, ticket)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, last = pipe(t)
	_, err = d.Offer("h", last)
	require.NoError(t, err, "one that was fetched counts no more")

	d.Close()
	_, err = last.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
	_, late := pipe(t)
	_, err = d.Offer("m", late)
	require.ErrorIs(t, err, net.ErrClosed)
	_, err = late.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestDesk_ClientsThatSayNothingKeepNoOtherOut(t *testing.T) {
	d, path := served(t)
	for range 400 {
		c, err := net.Dial("unix", path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
	}
	_, w := pipe(t)
	ticket, err := d.Offer("m", w)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	f, err := client.Receive(ctx, path, ticket)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func TestReceive_EndsWithItsContext(t *testing.T) {
	dir := t.TempDir()
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	require.NoError(t, err)
	defer l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = client.Receive(ctx, filepath.Join(dir, "s"), make([]byte, client.TicketBytes))
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
