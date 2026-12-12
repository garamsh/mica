package gateway_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/egress/internal/gateway"
	"github.com/garamsh/mvmd/lib/egressapi"
)

// control serves a gateway's control API on a unix socket and returns a client for it.
func control(t *testing.T, gw *gateway.Gateway) (*egressapi.Client, string) {
	// t.TempDir carries the test's name, which with a long TMPDIR passes the 107 bytes of a socket path.
	dir, err := os.MkdirTemp("", "s")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", socket)
	require.NoError(t, err)
	srv := &http.Server{Handler: gw.ControlHandler()}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return egressapi.NewClient(socket), socket
}

func TestControl_SetsTheTableAndAnswersHealth(t *testing.T) {
	f := newFixture(t)
	c, _ := control(t, f.gw)
	ctx := context.Background()

	h, err := c.Health(ctx)
	require.NoError(t, err)
	assert.False(t, h.Table)

	require.NoError(t, c.SetTable(ctx, table("api.example.com")))
	h, err = c.Health(ctx)
	require.NoError(t, err)
	assert.True(t, h.Table)
	assert.Equal(t, 1, h.Workspaces)
	assert.Equal(t, f.gatewayAddr(), h.Listen.String())
}

func TestControl_RefusesATableThatDoesNotCheckWith400(t *testing.T) {
	f := newFixture(t)
	c, _ := control(t, f.gw)
	err := c.SetTable(context.Background(), table("10.0.0.1"))
	var e *egressapi.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, http.StatusBadRequest, e.Status)
	assert.Contains(t, e.Message, "hosts[0]")
	assert.Empty(t, f.listens)
}

func TestControl_RefusesATableItCannotListenForWith503(t *testing.T) {
	gw := gateway.New(gateway.Config{
		Log:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		Listen: func(netip.Addr) (net.Listener, error) { return nil, errors.New("address not available") },
	})
	t.Cleanup(func() { _ = gw.Close() })
	c, _ := control(t, gw)
	err := c.SetTable(context.Background(), table("api.example.com"))
	var e *egressapi.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, http.StatusServiceUnavailable, e.Status)
}

func TestControl_RefusesAFieldTheTableDoesNotHave(t *testing.T) {
	f := newFixture(t)
	_, socket := control(t, f.gw)
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}}
	body := `{"listen":"10.88.0.1","workspaces":[],"rateLimit":10}`
	req, err := http.NewRequest(http.MethodPut, "http://egress"+egressapi.TablePath, strings.NewReader(body))
	require.NoError(t, err)
	resp, err := hc.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Empty(t, f.listens)

	req, err = http.NewRequest(http.MethodPut, "http://egress"+egressapi.TablePath, strings.NewReader(`{"listen":"10.88.0.1","workspaces":[]}`))
	require.NoError(t, err)
	resp, err = hc.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNoContent, resp.StatusCode, "control: the same table without the field is taken")
}

func TestControl_AnswersAWorkspacesCAAnd404ForOneWithout(t *testing.T) {
	f := newFixture(t)
	c, _ := control(t, f.gw)
	ctx := context.Background()
	require.NoError(t, c.SetTable(ctx, table("api.github.com")))

	_, err := c.Authority(ctx, workspaceID)
	var e *egressapi.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, http.StatusNotFound, e.Status, "a workspace that binds no secret has no CA")

	require.NoError(t, c.SetTable(ctx, boundTable([]string{"api.github.com"}, "api.github.com")))
	got, err := c.Authority(ctx, workspaceID)
	require.NoError(t, err)
	want, ok := f.gw.Authority(workspaceID)
	require.True(t, ok)
	assert.Equal(t, string(want), got)
	assert.True(t, strings.HasPrefix(got, "-----BEGIN CERTIFICATE-----"))

	_, err = c.Authority(ctx, "absent")
	require.ErrorAs(t, err, &e)
	assert.Equal(t, http.StatusNotFound, e.Status, "a workspace the table does not hold")
}
