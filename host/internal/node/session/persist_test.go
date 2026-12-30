package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

// memory is a Store in memory. fails keeps it from saving.
type memory struct {
	mu    sync.Mutex
	data  []byte
	fails bool
	// saving, when set, is sent to as a save begins, which then waits for hold.
	saving chan struct{}
	hold   chan struct{}
}

func (m *memory) Load() ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.data), nil
}

func (m *memory) Save(data []byte) error {
	if m.saving != nil {
		m.saving <- struct{}{}
		<-m.hold
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fails {
		return errors.New("the disk does not write")
	}
	m.data = slices.Clone(data)
	return nil
}

// restarted answers the computer of a program that began again: with what store holds now, and a
// guest that still runs what old's did.
func restarted(t *testing.T, old *Computer, p *policy, edit ...func(*commands)) (*Computer, *commands) {
	t.Helper()
	synctest.Wait()
	data, err := old.store.Load()
	require.NoError(t, err)
	guest := newCommands()
	// Under the old guest's lock: the old program's timers still signal it.
	commandsOf(old).set(func() {
		for _, was := range commandsOf(old).order {
			if was.end == nil {
				require.NoError(t, guest.Start(t.Context(), was.ref, nil))
				now := guest.order[len(guest.order)-1]
				now.input, now.closed, now.ignores, now.output = slices.Clone(was.input), was.closed, was.ignores, slices.Clone(was.output)
			}
		}
	})
	for _, e := range edit {
		e(guest)
	}
	c, err := NewComputer(p, guest, &memory{data: data}, noWake, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(c.Close)
	c.Wake()
	synctest.Wait()
	return c, guest
}

func TestAHaltOutlivesARestart(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		person := openAs(t, c, aPerson, rolePerson)
		person.must(halt(computerScope, rolePerson))

		after, _ := restarted(t, c, p)
		agent := runs(t, after, anAgent)
		agent.refused(reasonHalted, start(agent.l, "k"))
		agent.must(halt(computerScope, roleAgent))
		agent.refused(reasonForbidden, resume(computerScope, roleAgent))
		openAs(t, after, aPerson, rolePerson).must(resume(computerScope, rolePerson))
	})
}

// The halt is saved by the time it is answered, so that a program that ends right after has it.
func TestAHaltIsSavedBeforeItIsAnswered(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		openAs(t, c, aPerson, rolePerson).must(halt(computerScope, rolePerson))
		data, err := c.store.Load()
		require.NoError(t, err)
		assert.Contains(t, string(data), "haltedBy")
	})
}

func TestProcessesAfterARestart(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		agent, person := runs(t, c, anAgent), runs(t, c, aPerson)
		kept := agent.start("itself")
		agent.start("leased", withLease)
		mine := person.start("mine")

		after, guest := restarted(t, c, p)
		again := runs(t, after, anAgent)
		assert.Equal(t, kept.GetProcess(), again.start("itself").GetProcess(), "a start under the key is done once")
		require.Len(t, guest.order, 3, "nothing was started again")
		assert.Equal(t, []int32{sigTerm}, guest.signalsOf(t, again, "leased"), "its lease is over")
		assert.Empty(t, guest.signalsOf(t, again, "itself"))

		openAs(t, after, aPerson, rolePerson).must(halt(computerScope, rolePerson))
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm}, guest.signalsOf(t, again, "itself"), "a halt reaches what an agent started before the restart")
		owner := runs(t, after, aPerson)
		assert.Nil(t, owner.must(attach(owner.l, "mine")).GetProcess().GetEnd())
		assert.Equal(t, mine.GetProcess(), owner.must(attach(owner.l, "mine")).GetProcess().GetProcess())
	})
}

// A command that was being ended when the program ended is ended by the next one, also where no
// halt of the computer holds.
func TestAnEndingThatARestartCutIsFinished(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		agent := runs(t, c, anAgent)
		agent.start("k")
		commandsOf(c).set(func() { commandsOf(c).order[0].ignores = true })
		agent.must(halt(sessionScope, 0))

		_, guest := restarted(t, c, p)
		assert.Equal(t, []int32{sigTerm}, guest.signals(0))
		time.Sleep(killGrace)
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm, sigKill}, guest.signals(0))
	})
}

func TestInputAfterARestartGoesOnFromWhatWasTaken(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := runs(t, c, anAgent)
		id := s.start("k").GetProcess()
		m := s.media()
		m.write(s.l, id, 0, "ab", false)
		require.EqualValues(t, 2, m.taken())

		after, guest := restarted(t, c, p)
		again := runs(t, after, anAgent)
		status := again.must(attach(again.l, "k")).GetProcess()
		assert.EqualValues(t, 2, status.GetInputOffset())
		assert.EqualValues(t, 2, status.GetInputTaken())
		next := again.media()
		next.write(again.l, id, 2, "cd", false)
		assert.EqualValues(t, 4, next.taken())
		assert.Equal(t, "abcd", string(guest.order[0].input))
	})
}

// A client that was told less than was taken would send what the command does not get.
func TestWhatIsNotKnownOfTheInputAfterARestartIsNotTold(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := runs(t, c, anAgent)
		id := s.start("k").GetProcess()
		m := s.media()
		m.write(s.l, id, 0, "ab", false)
		require.EqualValues(t, 2, m.taken())

		after, guest := restarted(t, c, p, func(f *commands) { f.silent = true })
		for _, asked := range []func(lease string) *computerv1alpha1.ControlRequest{
			func(lease string) *computerv1alpha1.ControlRequest { return attach(lease, "k") },
			func(lease string) *computerv1alpha1.ControlRequest { return start(lease, "k") },
			list,
		} {
			again := runs(t, after, anAgent)
			again.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, asked(again.l))
		}
		again := runs(t, after, anAgent)
		attaches := again.send(attach(again.l, "k"))
		synctest.Wait()
		guest.set(func() { guest.silent = false })
		assert.EqualValues(t, 2, again.answer(attaches).GetProcess().GetInputOffset())
		assert.EqualValues(t, 2, again.must(list(again.l)).GetProcesses().GetProcesses()[0].GetInputOffset())
	})
}

// A command that cannot be saved is not started, since a halt after a restart would not reach it.
func TestAStartThatCannotBeSavedDoesNotRun(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		var logged bytes.Buffer
		c.log = slog.New(slog.NewTextHandler(&logged, nil))
		s := runs(t, c, anAgent)
		disk := c.store.(*memory)
		disk.mu.Lock()
		disk.fails = true
		disk.mu.Unlock()
		s.start("k")
		assert.EqualValues(t, 127, s.next(ended).GetProcessEnded().GetEnd().GetCode())
		assert.Empty(t, commandsOf(c).order)

		// The halt holds all the same, and is saved once the disk writes again.
		openAs(t, c, aPerson, rolePerson).must(halt(computerScope, rolePerson))
		time.Sleep(3 * retry)
		assert.Equal(t, 1, strings.Count(logged.String(), "not saved"), "it is said once for one failure")
		disk.mu.Lock()
		disk.fails = false
		disk.mu.Unlock()
		time.Sleep(2 * retry)
		synctest.Wait()
		data, err := disk.Load()
		require.NoError(t, err)
		assert.Contains(t, string(data), "haltedBy")
	})
}

// The halt is answered while the start before it is still being saved, so the command may not run.
func TestAStartThatAHaltOvertookDoesNotRun(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s := runs(t, c, anAgent)
		synctest.Wait()
		disk := c.store.(*memory)
		disk.saving, disk.hold = make(chan struct{}), make(chan struct{})
		id := s.send(start(s.l, "k"))
		<-disk.saving
		s.must(halt(sessionScope, 0))
		go func() {
			for range disk.saving {
			}
		}()
		close(disk.hold)
		assert.NotNil(t, s.answer(id).GetProcess())
		assert.EqualValues(t, 127, s.next(ended).GetProcessEnded().GetEnd().GetCode())
		synctest.Wait()
		assert.Empty(t, commandsOf(c).order)
		c.Close()
		close(disk.saving)
	})
}

func TestTheEndOfAProcessOutlivesARestart(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := runs(t, c, anAgent)
		s.start("k")
		commandsOf(c).print(0, "hello")
		s.must(signal(s.l, s.must(attach(s.l, "k")).GetProcess().GetProcess(), sigKill))
		synctest.Wait()
		commandsOf(c).set(func() { commandsOf(c).startErr = ErrNotStarted })
		s.start("bad")
		time.Sleep(keptEnded / 2)

		// The guest of the test knows no command that ended.
		after, _ := restarted(t, c, p)
		again := runs(t, after, anAgent)
		end := again.must(attach(again.l, "k")).GetProcess()
		assert.EqualValues(t, sigKill, end.GetEnd().GetSignal())
		assert.EqualValues(t, 5, end.GetEnd().GetEndOffset())
		assert.EqualValues(t, 5, end.GetNextOffset())
		assert.Equal(t, "the command did not start", again.start("bad").GetEnd().GetReason(), "it is not started again")
		time.Sleep(keptEnded/2 + time.Second)
		again = runs(t, after, anAgent)
		again.refused(reasonGone, attach(again.l, "k"))
	})
}

func TestTheEndOfTheInputOutlivesARestart(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := runs(t, c, anAgent)
		id := s.start("k").GetProcess()
		m := s.media()
		m.write(s.l, id, 0, "ab", true)
		require.EqualValues(t, 2, m.taken())

		after, _ := restarted(t, c, p)
		again := runs(t, after, anAgent)
		again.must(attach(again.l, "k"))
		next := again.media()
		next.write(again.l, id, 2, "cd", false)
		assert.Equal(t, reasonInvalid, next.refusal().GetReason())
	})
}

// A client goes on reading from where it was, also before the computer has read that far again.
func TestAReadGoesOnAfterARestart(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := runs(t, c, anAgent)
		id := s.start("k").GetProcess()
		commandsOf(c).print(0, "hello")
		stall := make(chan struct{})
		defer close(stall)

		after, _ := restarted(t, c, p, func(f *commands) { f.stall = stall })
		again := runs(t, after, anAgent)
		again.must(attach(again.l, "k"))
		m := again.media()
		m.read(again.l, id, 3)
		assert.Equal(t, "lo", string(m.output().GetData()))
	})
}

func TestAReadBeyondTheEndOfARestoredProcessIsRefusedOnceItEnded(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := runs(t, c, anAgent)
		id := s.start("k").GetProcess()
		commandsOf(c).print(0, "hello")

		after, guest := restarted(t, c, p)
		again := runs(t, after, anAgent)
		again.must(attach(again.l, "k"))
		m := again.media()
		m.read(again.l, id, 9)
		guest.set(func() { guest.order[0].end = &computerv1alpha1.ProcessEnd{} })
		assert.Equal(t, reasonInvalid, m.refusal().GetReason())
	})
}

func TestKeepHalt(t *testing.T) {
	agent, person, none := `{"version":1,"haltedBy":1}`, `{"version":1,"haltedBy":2}`, `{"version":1}`
	for name, tc := range map[string]struct{ from, to, want string }{
		"a halt goes on":                {agent, "", agent},
		"a later halt goes on":          {person, agent, person},
		"a resume goes on":              {none, person, none},
		"nothing saved changes nothing": {"", person, person},
	} {
		t.Run(name, func(t *testing.T) {
			to := &memory{data: []byte(tc.to)}
			if tc.to == "" {
				to.data = nil
			}
			from := &memory{data: []byte(tc.from)}
			if tc.from == "" {
				from.data = nil
			}
			require.NoError(t, KeepHalt(from, to))
			var want, got savedComputer
			require.NoError(t, json.Unmarshal([]byte(tc.want), &want))
			require.NoError(t, json.Unmarshal(to.data, &got))
			assert.Equal(t, want, got)
		})
	}
	require.Error(t, KeepHalt(&memory{data: []byte("{")}, &memory{}))
	require.Error(t, KeepHalt(&memory{data: []byte(agent)}, &memory{data: []byte(`{"version":2}`)}))
}

func TestAComputerThatCannotReadWhatWasSavedDoesNotOpen(t *testing.T) {
	for _, saved := range []string{"{", "{}", `{"version":2}`} {
		_, err := NewComputer(&policy{}, newCommands(), &memory{data: []byte(saved)}, noWake, slog.New(slog.DiscardHandler))
		assert.Error(t, err, saved)
	}
}

// What a computer was saved in may be another's, or gone, once Close returned.
func TestAClosedComputerSavesNothing(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		var logged bytes.Buffer
		c.log = slog.New(slog.NewTextHandler(&logged, nil))
		runs(t, c, anAgent).start("k")
		c.Close()
		synctest.Wait()
		assert.Empty(t, logged.String(), "what the close saved is not said to be lost")
		disk := c.store.(*memory)
		disk.data = nil
		c.mu.Lock()
		c.changed()
		c.mu.Unlock()
		assert.ErrorIs(t, c.persist(), ErrClosed)
		synctest.Wait()
		assert.Nil(t, disk.data)
	})
}

// signalsOf is what the guest's command of the caller's key was sent.
func (f *commands) signalsOf(t *testing.T, r runner, key string) []int32 {
	t.Helper()
	id := r.must(attach(r.l, key)).GetProcess().GetProcess()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Contains(t, f.run, id)
	return slices.Clone(f.run[id].signals)
}
