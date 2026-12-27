package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/nodeapi"
	v1alpha2 "github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// The guest's socket tables as /proc writes them: port 6080 listens on every
// IPv4 address, 5900 only holds a connection, 8080 listens on every IPv6
// address, and of the UNIX sockets docker.sock listens and bus is connected.
const (
	procTCP = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:17C0 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 9281 1 0000000000000000 100 0 0 10 0
   1: 0100007F:170C 0100007F:C350 01 00000000:00000000 00:00000000 00000000     0        0 9282 1 0000000000000000 20 4 30 10 -1
`
	procTCP6 = `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000000000000:1F90 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 9283 1 0000000000000000 100 0 0 10 0
`
	procUnix = `Num       RefCount Protocol Flags    Type St Inode Path
0000000000000000: 00000002 00000000 00010000 0001 01  9284 /var/run/docker.sock
0000000000000000: 00000003 00000000 00000000 0001 03  9285 /run/bus
0000000000000000: 00000003 00000000 00000000 0001 03  9286
`
)

func TestListening_ReadsTheGuestsSocketTables(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	rt.setState("m", v1alpha2.MachineState_MACHINE_STATE_RUNNING)
	rt.set(func() { rt.files[guestTCP] = []byte(procTCP) })
	rt.set(func() { rt.files[guestUnix] = []byte(procUnix) })

	open, err := listening(t.Context(), client, "m")
	require.NoError(t, err, "a guest without IPv6 has no tcp6 table")
	assert.Equal(t, map[string]bool{"tcp:6080": true, "unix:/var/run/docker.sock": true}, open)

	rt.set(func() { rt.files[guestTCP6] = []byte(procTCP6) })
	open, err = listening(t.Context(), client, "m")
	require.NoError(t, err)
	assert.True(t, open["tcp:8080"])

	_, err = listening(t.Context(), client, "absent")
	assert.Error(t, err)
}

// logsOf answers the entries of logged whose message is msg.
func logsOf(t *testing.T, logged *syncBuffer, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.Lines(logged.String()) {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if entry["msg"] == msg {
			out = append(out, entry)
		}
	}
	return out
}

// A combination's snapshot is taken once every address its baked plugins
// declare listens; one that does not within the bound is logged and the
// snapshot is taken all the same; and a plugin that declares none is not
// waited for (ADR 0208).
func TestTemplateSnapshot_WaitsForTheBakedServicesToListen(t *testing.T) {
	const listens = "tcp:6080"
	for name, tt := range map[string]struct {
		declared []string
		// opens is the read of the TCP table that first finds the port
		// listening, zero for never.
		opens     int
		reads     int
		listening bool
		warns     bool
	}{
		"ready":      {declared: []string{listens}, opens: 1, reads: 1, listening: true},
		"slow":       {declared: []string{listens}, opens: 4, reads: 4, listening: true},
		"never":      {declared: []string{listens, "unix:/run/never.sock"}, warns: true},
		"undeclared": {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBakeFixture(t, map[string]string{workspaceapi.AnnotationPrebake: `[["docker"]]`}, tt.declared...)
			var logged syncBuffer
			f.templates.log = slog.New(slog.NewJSONHandler(&logged, nil))
			f.templates.interval = 2 * time.Millisecond
			if tt.warns {
				f.templates.servicesTimeout = 50 * time.Millisecond
			}
			f.rt.set(func() { f.rt.files[guestTCP] = []byte("sl local_address\n") })
			reads := 0
			f.rt.set(func() {
				f.rt.onReadFile = func(path string) {
					if path != guestTCP {
						return
					}
					f.rt.mu.Lock()
					defer f.rt.mu.Unlock()
					if reads++; reads == tt.opens {
						f.rt.files[guestTCP] = []byte(procTCP)
					}
				}
			})
			listened := map[string]bool{}
			f.rt.set(func() {
				f.rt.onSnapshot = func(id string) {
					listened[id] = string(f.rt.files[guestTCP]) == procTCP
				}
			})

			f.start(t)
			f.settle(t)
			f.pass(t, 3)
			key, _ := f.record(t, f.dockerCombination(t))
			require.Contains(t, listened, templateID(key)+bootSnapshotSuffix)
			assert.Equal(t, tt.listening, listened[templateID(key)+bootSnapshotSuffix], "the port listens when the snapshot is taken")
			warned := logsOf(t, &logged, "a template snapshot is taken before its plugins' services listen")
			if tt.warns {
				require.Len(t, warned, 1)
				assert.Equal(t, "WARN", warned[0]["level"])
				assert.Equal(t, "team-a/base", warned[0]["template"])
				assert.Equal(t, []any{"docker tcp:6080", "docker unix:/run/never.sock"}, warned[0]["missing"])
				return
			}
			assert.Empty(t, warned)
			assert.Equal(t, tt.reads, reads)
		})
	}
}

// A read of the guest's tables that never answers is logged as such, not as
// services that do not listen, and the snapshot is taken all the same.
func TestTemplateSnapshot_SaysWhenTheGuestsTablesCannotBeRead(t *testing.T) {
	f := newBakeFixture(t, map[string]string{workspaceapi.AnnotationPrebake: `[["docker"]]`}, "tcp:6080")
	var logged syncBuffer
	f.templates.log = slog.New(slog.NewJSONHandler(&logged, nil))
	f.templates.interval = 2 * time.Millisecond
	f.templates.servicesTimeout = 50 * time.Millisecond
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	f.rt.set(func() { f.rt.onReadFile = func(string) { <-stuck } })

	f.start(t)
	f.settle(t)
	f.pass(t, 3)
	f.record(t, f.dockerCombination(t))
	assert.Empty(t, logsOf(t, &logged, "a template snapshot is taken before its plugins' services listen"))
	warned := logsOf(t, &logged, "a template snapshot is taken without knowing whether its plugins' services listen: the guest's socket tables could not be read")
	require.Len(t, warned, 1)
	assert.Contains(t, warned[0]["error"], guestTCP)
	assert.NotContains(t, warned[0], "missing")
}

// A template's Machine that goes down while its services are waited for ends
// the wait, and the snapshot is not made.
func TestTemplateSnapshot_StopsWaitingForAMachineThatEnded(t *testing.T) {
	f := newBakeFixture(t, map[string]string{workspaceapi.AnnotationPrebake: `[["docker"]]`}, "tcp:6080")
	var logged syncBuffer
	f.templates.log = slog.New(slog.NewJSONHandler(&logged, nil))
	f.templates.interval = 2 * time.Millisecond
	f.templates.servicesTimeout = 5 * time.Second
	f.rt.set(func() { f.rt.files[guestTCP] = []byte("sl local_address\n") })
	f.rt.set(func() {
		f.rt.onReadFile = func(string) {
			f.rt.mu.Lock()
			var ids []string
			for id := range f.rt.machines {
				if strings.HasPrefix(id, "template-") {
					ids = append(ids, id)
				}
			}
			f.rt.mu.Unlock()
			for _, id := range ids {
				f.rt.setState(id, v1alpha2.MachineState_MACHINE_STATE_STOPPED)
			}
		}
	})

	f.start(t)
	f.settle(t)
	f.pass(t, 3)
	assert.Len(t, f.shim.recs.Templates, 1, "only the template's own snapshot is made")
	failed := logsOf(t, &logged, "make a template snapshot")
	require.Len(t, failed, 1)
	assert.Contains(t, failed[0]["error"], "not running")
	assert.NotContains(t, logged.String(), "a template snapshot is taken", "the wait ended before its bound")
}

func TestReadGuestFile_RefusesAFileOverItsLimit(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	rt.setState("m", v1alpha2.MachineState_MACHINE_STATE_RUNNING)
	rt.set(func() { rt.files[guestTCP] = []byte("0123456789") })

	got, err := readGuestFile(t.Context(), client, "m", guestTCP, 10)
	require.NoError(t, err)
	assert.Equal(t, "0123456789", got)
	_, err = readGuestFile(t.Context(), client, "m", guestTCP, 9)
	assert.ErrorContains(t, err, "more than 9 bytes")
}

// claimedSandboxes is fakeSandboxes whose Sandboxes lose their labels, a warm
// pool's among them, once claimed is set, while others read them.
type claimedSandboxes struct {
	*fakeSandboxes
	claimed atomic.Bool
}

func (c *claimedSandboxes) Sandbox(ctx context.Context, ref nodeapi.Sandbox) (SandboxObject, error) {
	obj, err := c.fakeSandboxes.Sandbox(ctx, ref)
	if c.claimed.Load() {
		obj.Labels = nil
	}
	return obj, err
}

// Run restores a warm pool's VM once it is claimed while a template snapshot
// waits for a service that does not listen.
func TestTemplatesRun_WakesAClaimedSandboxWhileASnapshotWaits(t *testing.T) {
	f := newBakeFixture(t, map[string]string{workspaceapi.AnnotationPrebake: `[["docker"]]`}, "tcp:6080")
	f.templates.interval = 2 * time.Millisecond
	sandboxes := &claimedSandboxes{fakeSandboxes: f.sandboxes}
	f.templates.sandboxes = sandboxes
	waiting := make(chan struct{}, 1)
	f.rt.set(func() {
		f.rt.onReadFile = func(string) {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
	})
	f.start(t)
	f.pass(t, 1)
	f.record(t, "")
	pool := f.startListing(t, "[]", map[string]string{labelWarmPool: "h"})
	f.settle(t)
	snapshots := func() int {
		f.shim.mu.Lock()
		defer f.shim.mu.Unlock()
		return len(f.shim.recs.Templates)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.templates.Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("no snapshot waits for the service")
	}
	require.NotNil(t, record(t, f.shim, pool).Disk, "the pool's VM waits on the node's disk until the claim")
	sandboxes.claimed.Store(true)
	assert.Eventually(t, func() bool { return record(t, f.shim, pool).Disk == nil }, 5*time.Second, 2*time.Millisecond, "the claim restores it")
	assert.Equal(t, 1, snapshots(), "the combination's snapshot still waits")

	f.rt.mu.Lock()
	f.rt.files[guestTCP] = []byte(procTCP)
	f.rt.mu.Unlock()
	assert.Eventually(t, func() bool { return snapshots() == 2 }, 10*time.Second, 2*time.Millisecond, "it is made once the service listens")
}
