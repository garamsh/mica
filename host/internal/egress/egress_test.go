package egress_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/egress"
	"github.com/garamsh/mvmd/host/internal/egress/egresstest"
	"github.com/garamsh/mvmd/lib/egressapi"
)

// marker is a secret's sealed value, which neither the state file nor the log may hold (naru ADR
// 0104 item 7), and keyID the key it is sealed to.
var (
	marker = base64.StdEncoding.EncodeToString([]byte("sealed-MARKER-7f3a9c-" + strings.Repeat("x", 48)))
	keyID  = strings.Repeat("ab", 32)
)

var (
	listen = netip.MustParseAddr("10.77.0.1")
	ref    = egressapi.SecretRef{Caller: "alice", Name: "github"}
)

type rig struct {
	fake *egresstest.Gateway
	g    *egress.Gateway
	file string
	log  *bytes.Buffer
}

func start(t *testing.T) *rig {
	t.Helper()
	r := &rig{fake: egresstest.Start(t), file: filepath.Join(t.TempDir(), "egress.json"), log: &bytes.Buffer{}}
	r.g = r.open(t)
	return r
}

// open makes hostd's side again from the file, as a restart of hostd does.
func (r *rig) open(t *testing.T) *egress.Gateway { return r.openLive(t, nil) }

// openLive is open for a hostd whose mvmd answers its microVMs with live.
func (r *rig) openLive(t *testing.T, live func(context.Context) (map[string]netip.Addr, error)) *egress.Gateway {
	t.Helper()
	g, err := egress.New(egress.Config{
		Control: egressapi.NewClient(r.fake.Socket), Listen: listen, File: r.file, Live: live,
		Log: slog.New(slog.NewTextHandler(r.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	require.NoError(t, err)
	return g
}

func bound(source string) egress.Workspace {
	return egress.Workspace{
		ID: "ws-1", Source: netip.MustParseAddr(source), Hosts: []string{"api.github.com"},
		Bindings: []egressapi.Binding{{Placeholder: "PLACEHOLDER", Secret: ref}},
	}
}

func secret(value string) egressapi.Secret {
	return egressapi.Secret{SecretRef: ref, Hosts: []string{"api.github.com"}, Sealed: value, KeyID: keyID}
}

func TestPut_RefusesABindingToASecretTheHostWasNotGiven(t *testing.T) {
	r := start(t)
	ctx := context.Background()

	err := r.g.Put(ctx, "m1", bound("10.77.0.5"))
	require.ErrorIs(t, err, egress.ErrUnknownSecret)
	assert.Zero(t, r.fake.Tables(), "nothing reached the gateway")
	assert.Empty(t, r.g.Sources(), "the workspace is not kept")

	require.NoError(t, r.g.SetSecrets(ctx, []egressapi.Secret{secret(marker)}))
	require.NoError(t, r.g.Put(ctx, "m1", bound("10.77.0.5")), "control: the same workspace once the host holds the secret")
	tb, ok := r.fake.Table()
	require.True(t, ok)
	require.Len(t, tb.Workspaces, 1)
	assert.Equal(t, "ws-1", tb.Workspaces[0].ID)
	require.Len(t, tb.Secrets, 1)
	assert.Equal(t, marker, tb.Secrets[0].Sealed, "the gateway is given the sealed value as it came")
	assert.Equal(t, keyID, tb.Secrets[0].KeyID)
}

// A Machine that stops has its workspace removed, and the table then carries no sealed value of a
// secret no other running Machine binds, so the gateway drops the opened value (naru ADR 0104 item
// 8). A secret another running Machine binds stays.
func TestRemove_DropsTheSealedValueOfASecretNoRunningMachineBinds(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	require.NoError(t, r.g.SetSecrets(ctx, []egressapi.Secret{secret(marker)}))
	require.NoError(t, r.g.Put(ctx, "m1", bound("10.77.0.5")))
	w2 := bound("10.77.0.6")
	w2.ID = "ws-2"
	require.NoError(t, r.g.Put(ctx, "m2", w2))

	require.NoError(t, r.g.Remove(ctx, "m1"))
	tb, _ := r.fake.Table()
	require.Len(t, tb.Secrets, 1, "control: the secret another running Machine binds stays")
	assert.Equal(t, marker, tb.Secrets[0].Sealed)

	require.NoError(t, r.g.Remove(ctx, "m2"))
	tb, _ = r.fake.Table()
	assert.Empty(t, tb.Workspaces)
	assert.Empty(t, tb.Secrets, "no table carries the sealed value once no running Machine binds it")
}

func TestPut_KeepsNothingTheGatewayRefused(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	require.NoError(t, r.g.Put(ctx, "m1", egress.Workspace{ID: "ws-1", Source: netip.MustParseAddr("10.77.0.5")}))

	r.fake.Refuse("no")
	require.Error(t, r.g.Put(ctx, "m2", egress.Workspace{ID: "ws-2", Source: netip.MustParseAddr("10.77.0.6")}))
	assert.ElementsMatch(t, []netip.Addr{netip.MustParseAddr("10.77.0.5")}, r.g.Sources(), "the refused workspace is not kept")

	r.fake.Refuse("")
	require.NoError(t, r.g.Put(ctx, "m3", egress.Workspace{ID: "ws-3", Source: netip.MustParseAddr("10.77.0.7")}), "control: a table the gateway takes")
	tb, _ := r.fake.Table()
	var ids []string
	for _, w := range tb.Workspaces {
		ids = append(ids, w.ID)
	}
	assert.Equal(t, []string{"ws-1", "ws-3"}, ids)
}

func TestState_HoldsNoSecretValueAndTheLogNamesNone(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	require.NoError(t, r.g.SetSecrets(ctx, []egressapi.Secret{secret(marker)}))
	require.NoError(t, r.g.Put(ctx, "m1", bound("10.77.0.5")))
	r.fake.Refuse("refused")
	_ = r.g.Put(ctx, "m2", bound("10.77.0.6"))
	r.g.Check(ctx)

	tb, _ := r.fake.Table()
	require.Equal(t, marker, tb.Secrets[0].Sealed, "the setup: the gateway was given the sealed value")
	b, err := os.ReadFile(r.file)
	require.NoError(t, err)
	assert.Contains(t, string(b), "api.github.com", "control: the file holds the secret's hosts")
	assert.NotContains(t, string(b), marker, "the file holds no value")
	assert.NotEmpty(t, r.log.String(), "control: the refusal was logged")
	assert.NotContains(t, r.log.String(), marker, "the log holds no value")
	info, err := os.Stat(r.file)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestCheck_SetsTheTableAgainAfterTheGatewayRestarts(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	require.NoError(t, r.g.Put(ctx, "m1", egress.Workspace{ID: "ws-1", Source: netip.MustParseAddr("10.77.0.5")}))
	r.g.Check(ctx)
	require.True(t, r.g.Healthy())
	before := r.fake.Tables()
	r.g.Check(ctx)
	assert.Equal(t, before, r.fake.Tables(), "control: a gateway that holds the table is not given it again")

	r.fake.Restart()
	_, held := r.fake.Table()
	require.False(t, held, "the setup: the restarted gateway holds no table")
	r.g.Check(ctx)
	tb, held := r.fake.Table()
	require.True(t, held)
	require.Len(t, tb.Workspaces, 1)
	assert.True(t, r.g.Healthy())

	r.fake.Down(true)
	r.g.Check(ctx)
	assert.False(t, r.g.Healthy(), "a gateway that does not answer is not healthy")
}

func TestCheck_SetsTheForbiddenPrefixesAndAChangeOfThem(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	var mu sync.Mutex
	forbidden := []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24"), netip.MustParsePrefix("10.78.0.0/24")}
	g, err := egress.New(egress.Config{
		Control: egressapi.NewClient(r.fake.Socket), Listen: listen, File: r.file,
		Forbidden: func() []netip.Prefix {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(forbidden)
		},
		Log: slog.New(slog.NewTextHandler(r.log, nil)),
	})
	require.NoError(t, err)

	g.Check(ctx)
	tb, held := r.fake.Table()
	require.True(t, held)
	assert.Equal(t, forbidden, tb.Forbidden, "the first table forbids what Forbidden answers")
	before := r.fake.Tables()
	g.Check(ctx)
	assert.Equal(t, before, r.fake.Tables(), "control: unchanged prefixes are not set again")

	mu.Lock()
	forbidden = append(forbidden, netip.MustParsePrefix("100.64.0.0/24"))
	mu.Unlock()
	g.Check(ctx)
	tb, _ = r.fake.Table()
	assert.Equal(t, before+1, r.fake.Tables(), "a change, such as the mesh pool orch declares later, is set at the next check")
	assert.Equal(t, forbidden, tb.Forbidden)
	assert.True(t, g.Healthy())

	// A gateway that refuses the changed table keeps the one it held, and is not healthy until a
	// later check sets the change.
	r.fake.Refuse("refused")
	mu.Lock()
	forbidden = append(forbidden, netip.MustParsePrefix("100.64.1.0/24"))
	mu.Unlock()
	g.Check(ctx)
	assert.False(t, g.Healthy(), "a refused change is not healthy")
	tb, _ = r.fake.Table()
	assert.NotContains(t, tb.Forbidden, netip.MustParsePrefix("100.64.1.0/24"), "the gateway keeps its table")
	r.fake.Refuse("")
	g.Check(ctx)
	tb, _ = r.fake.Table()
	assert.Equal(t, forbidden, tb.Forbidden, "the next check sets the change")
	assert.True(t, g.Healthy())
}

func TestNew_ARestartOfHostdKeepsTheLiveWorkspacesAndNoValue(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	require.NoError(t, r.g.SetSecrets(ctx, []egressapi.Secret{secret(marker)}))
	require.NoError(t, r.g.Put(ctx, "m1", bound("10.77.0.5")))
	require.NoError(t, r.g.Put(ctx, "m2", egress.Workspace{ID: "ws-2", Source: netip.MustParseAddr("10.77.0.6")}))

	g := r.open(t)
	require.NoError(t, g.Keep(map[string]netip.Addr{"m1": netip.MustParseAddr("10.77.0.9")}))
	g.Check(ctx)
	tb, ok := r.fake.Table()
	require.True(t, ok)
	require.Len(t, tb.Workspaces, 1, "the workspace of the microVM gone is dropped")
	assert.Equal(t, netip.MustParseAddr("10.77.0.9"), tb.Workspaces[0].Source, "the source is the one mvmd reports")
	require.Len(t, tb.Secrets, 1, "the bound secret is carried with its hosts")
	assert.Equal(t, []string{"api.github.com"}, tb.Secrets[0].Hosts)
	assert.Empty(t, tb.Secrets[0].Sealed, "hostd kept no sealed value across its restart: the gateway refuses what needs it")
}

func TestSettle_SetsTheTableARefusedRemoveLeft(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	require.NoError(t, r.g.Put(ctx, "m1", egress.Workspace{ID: "ws-1", Source: netip.MustParseAddr("10.77.0.5")}))
	r.fake.Refuse("no")
	require.Error(t, r.g.Remove(ctx, "m1"))
	tb, _ := r.fake.Table()
	require.Len(t, tb.Workspaces, 1, "the setup: the gateway still holds the workspace")

	require.Error(t, r.g.Settle(ctx), "a gateway that still refuses is an error")
	r.fake.Refuse("")
	require.NoError(t, r.g.Settle(ctx))
	tb, _ = r.fake.Table()
	assert.Empty(t, tb.Workspaces, "the workspace of the microVM deleted is gone")
	n := r.fake.Tables()
	require.NoError(t, r.g.Settle(ctx))
	assert.Equal(t, n, r.fake.Tables(), "control: a gateway that took the table is not given it again")
}

func TestRemove_ARetryOfARefusedRemoveTakesTheWorkspaceOff(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	require.NoError(t, r.g.Put(ctx, "m1", egress.Workspace{ID: "ws-1", Source: netip.MustParseAddr("10.77.0.5")}))
	r.fake.Refuse("no")
	require.Error(t, r.g.Remove(ctx, "m1"))
	r.fake.Refuse("")
	require.NoError(t, r.g.Remove(ctx, "m1"))
	tb, _ := r.fake.Table()
	assert.Empty(t, tb.Workspaces, "the retry sets the table without the workspace")
	n := r.fake.Tables()
	require.NoError(t, r.g.Remove(ctx, "m1"))
	assert.Equal(t, n, r.fake.Tables(), "control: once the gateway took the table, removing nothing sets none")
}

func TestAuthority_IsAbsentForAWorkspaceWithNoIntercepted(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	require.NoError(t, r.g.SetSecrets(ctx, []egressapi.Secret{secret(marker)}))
	require.NoError(t, r.g.Put(ctx, "m1", bound("10.77.0.5")))
	require.NoError(t, r.g.Put(ctx, "m2", egress.Workspace{ID: "ws-2", Source: netip.MustParseAddr("10.77.0.6"), Hosts: []string{"example.com"}}))

	ca, ok, err := r.g.Authority(ctx, "ws-1")
	require.NoError(t, err)
	require.True(t, ok, "control: a workspace with an intercepted host has a CA")
	assert.Equal(t, egresstest.CA("ws-1"), ca)
	_, ok, err = r.g.Authority(ctx, "ws-2")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestRun_DropsTheWorkspaceOfAMicroVMMvmdNoLongerHolds(t *testing.T) {
	r := start(t)
	var mu sync.Mutex
	live := map[string]netip.Addr{"m1": netip.MustParseAddr("10.77.0.5"), "m2": netip.MustParseAddr("10.77.0.6")}
	r.g = r.openLive(t, func(context.Context) (map[string]netip.Addr, error) {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(live), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, r.g.Put(ctx, "m1", egress.Workspace{ID: "ws-1", Source: netip.MustParseAddr("10.77.0.5")}))
	require.NoError(t, r.g.Put(ctx, "m2", egress.Workspace{ID: "ws-2", Source: netip.MustParseAddr("10.77.0.6")}))
	done := make(chan struct{})
	go func() { r.g.Run(ctx, 10*time.Millisecond); close(done) }()
	defer func() { cancel(); <-done }()

	// m1 is deleted outside hostd, as by mvmctl, and its address is free for the next Machine.
	mu.Lock()
	delete(live, "m1")
	mu.Unlock()
	require.Eventually(t, func() bool {
		tb, _ := r.fake.Table()
		return len(tb.Workspaces) == 1
	}, 5*time.Second, 10*time.Millisecond, "the workspace of the Machine gone leaves the gateway")
	tb, _ := r.fake.Table()
	assert.Equal(t, "ws-2", tb.Workspaces[0].ID, "the live Machine's stays")
	_, held := r.g.Workspace("m1")
	assert.False(t, held)
}

func TestPut_DropsTheWorkspaceOfAnotherMicroVMAtItsSource(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	require.NoError(t, r.g.Put(ctx, "gone", egress.Workspace{ID: "ws-gone", Source: netip.MustParseAddr("10.77.0.5"), Hosts: []string{"example.com"}}))
	require.NoError(t, r.g.Put(ctx, "other", egress.Workspace{ID: "ws-other", Source: netip.MustParseAddr("10.77.0.6")}))

	require.NoError(t, r.g.Put(ctx, "new", egress.Workspace{ID: "ws-new", Source: netip.MustParseAddr("10.77.0.5")}))
	tb, _ := r.fake.Table()
	ids := []string{}
	for _, w := range tb.Workspaces {
		ids = append(ids, w.ID)
	}
	assert.ElementsMatch(t, []string{"ws-new", "ws-other"}, ids, "the new Machine does not inherit the hosts of the one its address was")

	require.NoError(t, r.g.Vacate(ctx, "unbound", netip.MustParseAddr("10.77.0.6")))
	_, held := r.g.Workspace("other")
	assert.False(t, held, "a Machine that binds nothing given the address vacates it too")
	tb, _ = r.fake.Table()
	assert.Len(t, tb.Workspaces, 1)
}
