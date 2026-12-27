package wire_test

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// serve answers each upgrade on a Unix socket by sending one message with a file at once.
func serve(t *testing.T) wire.Endpoint {
	t.Helper()
	dir, err := os.MkdirTemp("", "wire")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	name := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(name, []byte("content"), 0o600))
	socket := filepath.Join(dir, "s")
	lis, err := net.Listen("unix", socket)
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/c/no" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		c, err := wire.Accept(w, r, 64)
		if err != nil {
			return
		}
		defer c.Close()
		if _, err := c.Receive(&computerv1alpha1.MediaRequest{}); err != nil {
			return
		}
		f, err := os.Open(name)
		if err != nil {
			return
		}
		defer f.Close()
		_ = c.Send(&computerv1alpha1.PoolOpened{Pool: 7}, f)
		_ = c.Send(&computerv1alpha1.PoolClosed{Pool: 8})
		_, _ = c.Receive(&computerv1alpha1.MediaRequest{})
	})}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { _ = srv.Close() })
	return wire.Endpoint{URL: "http://computer/c", Socket: socket}
}

func TestConn_PassesMessagesAndDescriptors(t *testing.T) {
	c, err := serve(t).Dial(t.Context(), "media", nil, 64)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.Send(&computerv1alpha1.MediaRequest{Id: 1}))

	var opened computerv1alpha1.PoolOpened
	files, err := c.Receive(&opened)
	require.NoError(t, err)
	assert.Equal(t, uint64(7), opened.GetPool())
	require.Len(t, files, 1)
	defer files[0].Close()
	data, err := io.ReadAll(files[0])
	require.NoError(t, err)
	assert.Equal(t, "content", string(data))

	var closed computerv1alpha1.PoolClosed
	files, err = c.Receive(&closed)
	require.NoError(t, err)
	assert.Empty(t, files)
	assert.Equal(t, uint64(8), closed.GetPool())
}

func TestConn_EndsOnAMessageAboveTheLimit(t *testing.T) {
	c, err := serve(t).Dial(t.Context(), "media", nil, 64)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SendBytes([]byte(strings.Repeat("x", 65))))
	_, err = c.Receive(&computerv1alpha1.PoolOpened{})
	assert.Error(t, err)
}

func TestConn_DecodesNoMessageItsCheckRefuses(t *testing.T) {
	ours, theirs := net.Pipe()
	c := wire.NewConn(ours, 64)
	c.Check(func(message []byte) error {
		if len(message) > 2 {
			return errors.New("it is too long")
		}
		return nil
	})
	said := make(chan error, 1)
	go func() {
		peer := wire.NewConn(theirs, 64)
		_ = peer.Send(&computerv1alpha1.PoolOpened{Pool: 8})
		_ = peer.Send(&computerv1alpha1.PoolOpened{Pool: 1 << 40})
		_, err := theirs.Write([]byte{0})
		said <- err
	}()
	m := &computerv1alpha1.PoolOpened{}
	_, err := c.Receive(m)
	require.NoError(t, err)
	assert.Equal(t, uint64(8), m.GetPool())
	_, err = c.Receive(m)
	require.ErrorIs(t, err, wire.ErrProtocol)
	assert.ErrorContains(t, err, "it is too long")
	assert.Equal(t, uint64(8), m.GetPool(), "it was decoded")
	assert.Error(t, <-said, "the connection goes on")
}

func TestDial_AnswersARefusal(t *testing.T) {
	_, err := serve(t).Dial(t.Context(), "no", nil, 64)
	var refused *wire.RefusedError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, http.StatusForbidden, refused.Status)
}

func TestUnknownField(t *testing.T) {
	move := &pointerv1alpha1.Move{To: &pointerv1alpha1.Position{X: 1}}
	act := &computerv1alpha1.Act{Action: &computerv1alpha1.Act_Pointer{Pointer: &pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Move{Move: move}}}}
	assert.False(t, wire.UnknownField(act))
	move.To.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1))
	data, err := proto.Marshal(act)
	require.NoError(t, err)
	var got computerv1alpha1.Act
	require.NoError(t, proto.Unmarshal(data, &got))
	assert.True(t, wire.UnknownField(&got), "a field three messages down")
}

func TestOriginAllowed(t *testing.T) {
	listed := []string{"https://screen.example"}
	for origin, want := range map[string]bool{"https://screen.example": true, "https://page.example": false, "http://screen.example": false, "null": false, "": false} {
		r := &http.Request{Header: http.Header{"Origin": {origin}}}
		assert.Equal(t, want, wire.OriginAllowed(r, listed), origin)
		assert.False(t, wire.OriginAllowed(r, nil), origin)
	}
	assert.True(t, wire.OriginAllowed(&http.Request{}, nil), "a program that is no browser names none")
}

func TestConn_TakesNoDescriptorsItDoesNotAskFor(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s")
	lis, err := net.Listen("unix", socket)
	require.NoError(t, err)
	defer lis.Close()
	raw, err := net.Dial("unix", socket)
	require.NoError(t, err)
	peer := wire.NewConn(raw, 64)
	defer peer.Close()
	taken, err := lis.Accept()
	require.NoError(t, err)
	c := wire.NewConn(taken, 64)
	defer c.Close()
	f, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, peer.Send(&computerv1alpha1.PoolClosed{Pool: 8}, f))
	files, err := c.Receive(&computerv1alpha1.PoolClosed{})
	require.ErrorIs(t, err, wire.ErrProtocol)
	assert.Empty(t, files)
	_, err = peer.Receive(&computerv1alpha1.PoolClosed{})
	assert.Error(t, err, "the connection ended")
}

func TestConn_SendsNoMessageAboveTheLimit(t *testing.T) {
	c, err := serve(t).Dial(t.Context(), "media", nil, 64)
	require.NoError(t, err)
	defer c.Close()
	require.ErrorIs(t, c.Send(&computerv1alpha1.LeaseLost{Lease: strings.Repeat("x", 65)}), wire.ErrTooLong)
	require.NoError(t, c.Send(&computerv1alpha1.MediaRequest{Id: 1}), "the connection goes on")
}
