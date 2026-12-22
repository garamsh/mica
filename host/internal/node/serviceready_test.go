package node

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/nodeapi"
	v1alpha2 "github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/workspaceapi"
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
	rt.files[guestTCP] = []byte(procTCP)
	rt.files[guestUnix] = []byte(procUnix)

	open, err := listening(t.Context(), client, "m")
	require.NoError(t, err, "a guest without IPv6 has no tcp6 table")
	assert.Equal(t, map[string]bool{"tcp:6080": true, "unix:/var/run/docker.sock": true}, open)

	rt.files[guestTCP6] = []byte(procTCP6)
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
			f.rt.files[guestTCP] = []byte("sl local_address\n")
			reads := 0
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
			listened := map[string]bool{}
			f.rt.onSnapshot = func(id string) {
				listened[id] = string(f.rt.files[guestTCP]) == procTCP
			}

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

// A claimed warm pool's VM is restored while a template snapshot waits for a
// service that does not listen.
func TestTemplates_WakesAClaimedSandboxWhileASnapshotWaits(t *testing.T) {
	f := newBakeFixture(t, map[string]string{workspaceapi.AnnotationPrebake: `[["docker"]]`}, "tcp:6080")
	f.templates.interval = 2 * time.Millisecond
	waiting := make(chan struct{}, 1)
	f.rt.onReadFile = func(string) {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	f.start(t)
	f.pass(t, 1)
	f.record(t, "")
	pool := f.startListing(t, "[]", map[string]string{labelWarmPool: "h"})
	require.NotNil(t, record(t, f.shim, pool).Disk, "the pool's VM waits on the node's disk")
	delete(f.sandboxes.objects[nodeapi.Sandbox{Namespace: "team-a", Name: "ws-2"}].Labels, labelWarmPool)

	f.settle(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.templates.makeSnapshots(t.Context())
	}()
	<-waiting
	f.templates.wakeClaimed(t.Context())
	assert.Nil(t, record(t, f.shim, pool).Disk, "the claim restores it")
	select {
	case <-done:
		t.Fatal("the snapshot did not wait")
	default:
	}
	f.rt.mu.Lock()
	f.rt.files[guestTCP] = []byte(procTCP)
	f.rt.mu.Unlock()
	<-done
}
