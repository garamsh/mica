package machine_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// terminal is an exec on a terminal of 24 rows and 80 columns.
var terminal = machine.ExecSpec{Command: []string{"sh"}, Terminal: &machine.TerminalSize{Rows: 24, Columns: 80}}

// agentOfTheBoot is what the memory guest's agent says of itself unless told
// otherwise.
var agentOfTheBoot = &machine.GuestAgent{Version: "memory", Features: []string{machine.FeatureTerminal, machine.FeatureRemoveFile, machine.FeaturePlugins, machine.FeatureContainers, machine.FeatureClaims, machine.FeatureHoldOutput, machine.FeatureSharedMemory, machine.FeatureProcessGroup, machine.FeatureDrivers, machine.FeatureWholeRead}}

// oldAgent is an agent from before every feature: it names none.
var oldAgent = machine.GuestAgent{Version: "0.0.1"}

// ADR 0118 item 12: Inspect reports what the guest's agent said of itself at
// the Machine's last boot, the record and a reopened daemon keep it, a
// snapshot records it and a Machine restored from it has it.
func TestInspect_ReportsTheGuestAgentOfTheBoot(t *testing.T) {
	ctx := context.Background()

	t.Run("a Machine that never booted reports none", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateCreated)
		assert.Nil(t, e.requireState(t, "m", machine.StateCreated).Agent)
	})

	t.Run("a started Machine reports its agent, and a stop and a reopened daemon keep it", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateRunning)
		assert.Equal(t, agentOfTheBoot, e.requireState(t, "m", machine.StateRunning).Agent)
		rec, _ := e.store.Record("m")
		assert.Equal(t, agentOfTheBoot, rec.Machine.Agent, "the record keeps it")

		require.NoError(t, e.svc.Stop(ctx, "m", 0))
		m, err := e.reopened(t).Inspect(ctx, "m")
		require.NoError(t, err)
		assert.Equal(t, agentOfTheBoot, m.Agent)
	})

	t.Run("the next start records the agent it meets", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateRunning)
		require.NoError(t, e.svc.Stop(ctx, "m", 0))
		e.guest.SetAgent(oldAgent)
		require.NoError(t, e.svc.Start(ctx, "m"))
		assert.Equal(t, &oldAgent, e.requireState(t, "m", machine.StateRunning).Agent)
	})

	t.Run("a restored Machine has the agent its snapshot recorded", func(t *testing.T) {
		e := newEnv(snapshotCaps...)
		e.guest.SetAgent(machine.GuestAgent{Version: "1.2.3", Features: []string{machine.FeatureTerminal}})
		e.snapshottedWith(t, "src", func(*machine.Spec) {})
		want := &machine.GuestAgent{Version: "1.2.3", Features: []string{machine.FeatureTerminal}}
		got, _, err := e.snaps.Get(ctx, "snap")
		require.NoError(t, err)
		assert.Equal(t, want, got.Agent, "the snapshot records it")

		// The guest would now answer another agent at a boot; a restore boots
		// nothing, so the Machine keeps the snapshot's.
		e.guest.SetAgent(oldAgent)
		require.NoError(t, e.svc.RestoreSnapshot(ctx, "new", "r-new", "snap", narrowPolicy))
		assert.Equal(t, want, e.requireState(t, "new", machine.StateRunning).Agent)
	})

	t.Run("an OS-form Machine reports none", func(t *testing.T) {
		e, _ := osEnv(t)
		e.osCreated(t, "m")
		require.NoError(t, e.svc.Start(ctx, "m"))
		assert.Nil(t, e.requireState(t, "m", machine.StateRunning).Agent)
	})
}

// An exec on a terminal reaches a guest whose agent named the feature with its
// size, takes input without Stdin, and is resized; one on a Machine whose
// agent did not name it is refused before any guest is asked, since that agent
// would run it on pipes.
func TestExec_OnATerminal(t *testing.T) {
	ctx := context.Background()

	t.Run("an agent that serves the terminal", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateRunning)
		_, err := e.svc.Exec(ctx, "m", "t", "r", terminal)
		require.NoError(t, err)
		assert.Equal(t, []machine.TerminalSize{{Rows: 24, Columns: 80}}, e.guest.TerminalSizes("t"))

		taken, err := e.svc.WriteExecInput(ctx, "m", "t", 0, []byte("ls\n"), false)
		require.NoError(t, err)
		assert.Equal(t, uint64(3), taken.Accepted)

		require.NoError(t, e.svc.ResizeTerminal(ctx, "m", "t", machine.TerminalSize{Rows: 50, Columns: 132}))
		assert.Equal(t, []machine.TerminalSize{{Rows: 24, Columns: 80}, {Rows: 50, Columns: 132}}, e.guest.TerminalSizes("t"))

		// A repeat is the same call; another size under the same request is
		// another call.
		_, err = e.svc.Exec(ctx, "m", "t", "r", terminal)
		require.NoError(t, err)
		other := terminal
		other.Terminal = &machine.TerminalSize{Rows: 25, Columns: 80}
		_, err = e.svc.Exec(ctx, "m", "t", "r", other)
		requireKind(t, err, machine.ErrConflict)

		// The ledger keeps the size through a reopened daemon: the repeat is
		// still the same call there.
		_, err = e.reopened(t).Exec(ctx, "m", "t", "r", terminal)
		require.NoError(t, err)
	})

	t.Run("an agent that does not serve it", func(t *testing.T) {
		e := newEnv()
		e.guest.SetAgent(oldAgent)
		e.inState(t, "m", machine.StateRunning)
		_, err := e.svc.Exec(ctx, "m", "t", "r", terminal)
		requireKind(t, err, machine.ErrPreconditionFailed)
		assert.Zero(t, e.guest.Started("t"), "no guest was asked")

		// Control: the same agent runs a command on pipes, and a resize of it
		// is refused for the same reason before the exec is looked at.
		_, err = e.svc.Exec(ctx, "m", "p", "r2", echo)
		require.NoError(t, err)
		requireKind(t, e.svc.ResizeTerminal(ctx, "m", "p", machine.TerminalSize{Rows: 1, Columns: 1}), machine.ErrPreconditionFailed)
		assert.Zero(t, e.guest.Calls("resize-terminal"))
	})

	t.Run("a size out of range is invalid and reaches no guest", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateRunning)
		for i, size := range []machine.TerminalSize{{Rows: 0, Columns: 80}, {Rows: 24, Columns: 0}, {Rows: 65536, Columns: 80}, {Rows: 24, Columns: 65536}} {
			spec := terminal
			spec.Terminal = &size
			_, err := e.svc.Exec(ctx, "m", machine.ExecID(rune('a'+i)), "r", spec)
			requireKind(t, err, machine.ErrInvalid)
		}
		assert.Zero(t, e.guest.Calls("exec"))

		// Control: the largest size is taken.
		spec := terminal
		spec.Terminal = &machine.TerminalSize{Rows: 65535, Columns: 65535}
		_, err := e.svc.Exec(ctx, "m", "big", "r", spec)
		require.NoError(t, err)
	})
}

func TestResizeTerminal_Refusals(t *testing.T) {
	ctx := context.Background()
	size := machine.TerminalSize{Rows: 30, Columns: 100}
	refusedUnlessRunning(t, func(e *env) error { return e.svc.ResizeTerminal(ctx, "m", "x", size) })

	e := newEnv()
	e.inState(t, "m", machine.StateRunning)
	_, err := e.svc.Exec(ctx, "m", "t", "r", terminal)
	require.NoError(t, err)
	_, err = e.svc.Exec(ctx, "m", "p", "r2", echo)
	require.NoError(t, err)

	requireKind(t, e.svc.ResizeTerminal(ctx, "m", "", size), machine.ErrInvalid)
	requireKind(t, e.svc.ResizeTerminal(ctx, "m", "entrypoint", size), machine.ErrInvalid)
	requireKind(t, e.svc.ResizeTerminal(ctx, "m", "t", machine.TerminalSize{Rows: 0, Columns: 1}), machine.ErrInvalid)
	requireKind(t, e.svc.ResizeTerminal(ctx, "m", "unknown", size), machine.ErrNotFound)
	requireKind(t, e.svc.ResizeTerminal(ctx, "m", "p", size), machine.ErrPreconditionFailed)
	assert.Zero(t, e.guest.Calls("resize-terminal"), "none of these reached the guest")

	e.guest.Finish("t", 0)
	requireKind(t, e.svc.ResizeTerminal(ctx, "m", "t", size), machine.ErrPreconditionFailed)
	assert.Equal(t, 1, e.guest.Calls("resize-terminal"), "the guest answered for a command that ended")
}
