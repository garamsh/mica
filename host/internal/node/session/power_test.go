package session

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

const reasonAsleep = computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP

func isPower(p computerv1alpha1.Power) func(*computerv1alpha1.ControlEvent) bool {
	return func(e *computerv1alpha1.ControlEvent) bool { return e.GetState().GetPower() == p }
}

func TestAnAcquireWakesTheComputer(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		wakes := 0
		c.wake = func(context.Context) error { wakes++; c.Wake(); return nil }
		agent := runs(t, c, anAgent)
		id := agent.start("before").GetProcess()
		before := c.state().GetGeneration()
		c.Sleep()
		assert.Equal(t, before, agent.next(isPower(asleep)).GetState().GetGeneration(), "a sleep raises no generation")
		assert.Equal(t, asleep, c.Description("c", nil, false).GetState().GetPower())
		agent.refused(reasonAsleep, start(agent.l, "k"))
		agent.refused(reasonAsleep, signal(agent.l, id, 10))
		assert.Equal(t, id, agent.start("before").GetProcess(), "a start that was done is answered")

		agent.must(acquire(roleAgent))
		assert.Equal(t, 1, wakes)
		assert.Equal(t, before+1, agent.next(isPower(awake)).GetState().GetGeneration())
		agent.start("after")
		agent.must(acquire(roleAgent))
		assert.Equal(t, 1, wakes, "an awake computer is not woken")
	})
}

func TestAComputerThatDoesNotWakeGivesNoLease(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		wakes := 0
		c.wake = func(context.Context) error { wakes++; return errors.New("there is no room") }
		agent := openAs(t, c, anAgent, roleAgent)
		c.Sleep()
		agent.refused(reasonAsleep, acquire(roleAgent))
		require.Equal(t, 1, wakes)

		p.set(func(_ context.Context, _ Principal, a Ask) (Decision, bool) { return Refuse, true })
		agent.refused(reasonForbidden, acquire(roleAgent))
		assert.Equal(t, 1, wakes, "who may not use the computer does not wake it")
	})
}

// A wake takes as long as a guest does, in which the rest goes on and the right may be taken away.
func TestASessionGoesOnWhileAnAcquireWakesTheComputer(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		wake := make(chan struct{})
		c.wake = func(ctx context.Context) error {
			select {
			case <-wake:
				c.Wake()
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		agent := openAs(t, c, anAgent, roleAgent)
		c.Sleep()
		for range leasesPerSession {
			agent.send(acquire(roleAgent))
		}
		asked := time.Now()
		agent.refused(reasonLimit, acquire(roleAgent))
		agent.must(renew(""))
		agent.must(halt(sessionScope, 0))
		assert.Zero(t, time.Since(asked), "none of it waits for the wake")

		var anew atomic.Bool
		p.set(func(_ context.Context, _ Principal, a Ask) (Decision, bool) {
			if a.Fresh {
				anew.Store(true)
			}
			return Refuse, a.Fresh
		})
		close(wake)
		for refused := 0; refused < leasesPerSession; {
			if a := agent.receive().GetAnswer(); a != nil {
				assert.Equal(t, reasonForbidden, a.GetRefusal().GetReason())
				refused++
			}
		}
		assert.True(t, anew.Load(), "the policy is asked anew")
		p.set(nil)
		for range leasesPerSession {
			agent.must(acquire(roleAgent))
		}
	})
}

// Another may have woken the computer though this wake failed.
func TestAWakeThatFailedGivesNoLeaseByTheFirstDecision(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		c.wake = func(context.Context) error {
			c.Wake()
			p.set(func(context.Context, Principal, Ask) (Decision, bool) { return Refuse, true })
			return errors.New("the answer was lost")
		}
		agent := openAs(t, c, anAgent, roleAgent)
		c.Sleep()
		agent.refused(reasonForbidden, acquire(roleAgent))
	})
}

func TestACredentialThatExpiredWhileTheComputerWokeGivesNoLease(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		c.wake = func(context.Context) error { time.Sleep(10 * time.Second); c.Wake(); return nil }
		who := anAgent
		who.Expires = time.Now().Add(5 * time.Second)
		agent := open(t, c, who)
		c.Sleep()
		agent.refused(reasonExpired, acquire(roleAgent))
	})
}

// askedGuest notes what the guest was asked, in order.
type askedGuest struct {
	*commands
	asked chan string
}

func (g askedGuest) note(what string) {
	select {
	case g.asked <- what:
	default:
	}
}

func (g askedGuest) Start(ctx context.Context, ref ProcessRef, spec *computerv1alpha1.StartProcess) error {
	g.note("start")
	return g.commands.Start(ctx, ref, spec)
}

func (g askedGuest) Signal(ctx context.Context, ref ProcessRef, n int32) error {
	// A guest is slow to answer.
	time.Sleep(time.Second)
	g.note("signal")
	return g.commands.Signal(ctx, ref, n)
}

func (g askedGuest) WriteInput(ctx context.Context, ref ProcessRef, offset uint64, data []byte, end bool) (uint64, error) {
	g.note("input")
	return g.commands.WriteInput(ctx, ref, offset, data, end)
}

// CC-27: what a halt ended in a computer that sleeps is sent SIGTERM before the guest is asked anything.
func TestAWakeEndsWhatWasHaltedBeforeAnythingElse(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		agent, person := runs(t, c, anAgent), runs(t, c, aPerson)
		agent.start("halted")
		mine := person.start("mine").GetProcess()
		m := person.media()
		guest := askedGuest{commands: commandsOf(c), asked: make(chan string, 8)}
		c.guest, c.processes = guest, whileAwake{Processes: guest, c: c}

		c.Sleep()
		person.must(halt(computerScope, rolePerson))
		m.write(person.l, mine, 0, "typed", false)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Empty(t, guest.asked, "nothing is asked of a guest that sleeps")
		assert.Empty(t, guest.signals(0))

		woke := time.Now()
		done := make(chan struct{})
		go func() { c.Wake(); close(done) }()
		synctest.Wait()
		person.refused(reasonAsleep, start(person.l, "early"))
		<-done
		assert.Equal(t, []int32{sigTerm}, guest.signals(0), "it was sent by the time the wake is done")
		assert.Equal(t, time.Second, time.Since(woke))
		assert.Equal(t, "signal", <-guest.asked)
		synctest.Wait()
		assert.EqualValues(t, "typed", guest.order[1].input, "input that came while it slept is given")
		person.start("late")
	})
}

func TestAWakeWaitsForAGuestOnlySoLong(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		agent := runs(t, c, anAgent)
		agent.start("k")
		c.Sleep()
		agent.must(halt(computerScope, roleAgent))
		commandsOf(c).set(func() { commandsOf(c).hang = true })
		woke := time.Now()
		c.Wake()
		assert.Equal(t, signalTimeout, time.Since(woke))
		assert.Equal(t, awake, c.state().GetPower())
		commandsOf(c).set(func() { commandsOf(c).hang = false })
		time.Sleep(signalTimeout)
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm}, commandsOf(c).signals(0), "it is sent again")
	})
}

// A signal that was on its way as a snapshot was taken may have reached a guest that does not go on.
func TestASignalThatASleepOvertookIsNotTakenAsDone(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		agent := runs(t, c, anAgent)
		id := agent.start("k").GetProcess()
		guest := askedGuest{commands: commandsOf(c), asked: make(chan string, 8)}
		c.guest, c.processes = guest, whileAwake{Processes: guest, c: c}
		guest.set(func() { guest.order[0].ignores = true })

		signalled := agent.send(signal(agent.l, id, 10))
		synctest.Wait()
		c.Sleep()
		assert.Equal(t, reasonAsleep, agent.answer(signalled).GetRefusal().GetReason())
		c.Wake()

		agent.must(halt(computerScope, roleAgent))
		synctest.Wait()
		c.Sleep()
		time.Sleep(time.Minute)
		require.Equal(t, []int32{10, sigTerm}, guest.signals(0))
		c.Wake()
		assert.Equal(t, []int32{sigTerm}, guest.signals(0)[2:], "the halt's is sent again")
		time.Sleep(killGrace + 10*time.Second)
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm, sigKill}, guest.signals(0)[2:])
	})
}

// A guest that is kept in a snapshot runs on for a while as another, which ends what the kept one has.
func TestWhatAGuestDoesAfterItsSleepIsNotTaken(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		agent := runs(t, c, anAgent)
		id := agent.start("k").GetProcess()
		m := agent.media()
		m.read(agent.l, id, 0)
		commandsOf(c).print(0, "before")
		assert.Equal(t, "before", string(m.output().GetData()))
		agent.start("quiet")

		c.Sleep()
		commandsOf(c).set(func() { commandsOf(c).order[1].end = &computerv1alpha1.ProcessEnd{Code: 143, Signal: sigTerm} })
		commandsOf(c).print(0, " and after")
		commandsOf(c).set(func() { commandsOf(c).order[0].end = &computerv1alpha1.ProcessEnd{Code: 143, Signal: sigTerm} })
		synctest.Wait()
		status := agent.must(attach(agent.l, "k")).GetProcess()
		assert.Nil(t, status.GetEnd())
		assert.EqualValues(t, len("before"), status.GetNextOffset())
		assert.Nil(t, agent.must(attach(agent.l, "quiet")).GetProcess().GetEnd(), "nor an end that no output came before")

		// The other guest has what this one had at its sleep.
		kept := newCommands()
		require.NoError(t, kept.Start(t.Context(), ProcessRef{ID: id}, nil))
		kept.order[0].output = []byte("before")
		c.Close()
		data, err := c.store.Load()
		require.NoError(t, err)
		next, err := NewComputer(p, kept, &memory{data: data}, noWake, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		defer next.Close()
		next.Wake()
		again := runs(t, next, anAgent)
		assert.Equal(t, id, again.start("k").GetProcess())
		assert.Nil(t, again.must(attach(again.l, "k")).GetProcess().GetEnd())
	})
}

// What is halted is ended in the guest that a snapshot was taken of, which may run for long, and in the
// one that goes on from it.
func TestAHaltAfterADepartureReachesBothGuests(t *testing.T) {
	for name, halted := range map[string]func(*Computer, runner){
		"after it": func(c *Computer, agent runner) { c.Depart(); agent.must(halt(computerScope, roleAgent)) },
		"before it": func(c *Computer, agent runner) {
			agent.must(halt(computerScope, roleAgent))
			synctest.Wait()
			c.Depart()
		},
		"in a computer that slept before it": func(c *Computer, agent runner) {
			c.Sleep()
			agent.must(halt(computerScope, roleAgent))
			c.Depart()
		},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, c *Computer, p *policy) {
				agent := runs(t, c, anAgent)
				agent.start("k")
				guest := commandsOf(c)
				guest.set(func() { guest.order[0].ignores, guest.fails = true, 1 })
				halted(c, agent)
				c.Depart()
				time.Sleep(killGrace + 5*time.Second)
				synctest.Wait()
				sent := guest.signals(0)
				require.GreaterOrEqual(t, len(sent), 2)
				assert.Equal(t, []int32{sigTerm, sigKill}, sent[len(sent)-2:])
				assert.Nil(t, agent.must(attach(agent.l, "k")).GetProcess().GetEnd(), "its end is the other guest's to tell")

				c.Close()
				data, err := c.store.Load()
				require.NoError(t, err)
				kept := newCommands()
				require.NoError(t, kept.Start(t.Context(), guest.order[0].ref, nil))
				next, err := NewComputer(p, kept, &memory{data: data}, noWake, slog.New(slog.DiscardHandler))
				require.NoError(t, err)
				defer next.Close()
				next.Wake()
				assert.Equal(t, []int32{sigTerm}, kept.signals(0))
			})
		})
	}
}

// A suspend may be given up after all, and the guest runs on as the computer's.
func TestAWakeAfterADepartureEndsWhatWasHaltedMeanwhile(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		agent := runs(t, c, anAgent)
		agent.start("k")
		commandsOf(c).set(func() { commandsOf(c).order[0].ignores = true })
		c.Depart()
		agent.must(halt(computerScope, roleAgent))
		time.Sleep(time.Second)
		c.Wake()
		time.Sleep(killGrace + time.Second)
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm, sigTerm, sigKill}, commandsOf(c).signals(0))
		assert.EqualValues(t, sigKill, agent.must(attach(agent.l, "k")).GetProcess().GetEnd().GetSignal())
	})
}

func TestWhatEndedWithItsLeaseInASleepingComputerIsEndedByTheNext(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		agent := runs(t, c, anAgent)
		agent.start("leased", withLease)
		c.Sleep()
		time.Sleep(2 * sessionTTL)
		synctest.Wait()
		assert.Empty(t, commandsOf(c).signals(0))
		closing := time.Now()
		c.Close()
		assert.Zero(t, time.Since(closing), "nothing is waited for in a guest that sleeps")
		_, guest := restarted(t, c, p)
		assert.Equal(t, []int32{sigTerm}, guest.signals(0))
	})
}

// The SIGKILL of a halt that a sleep cut off is sent after it, however long the sleep was.
func TestTheEndOfAGroupGoesOnAfterASleep(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		agent := runs(t, c, anAgent)
		agent.start("k")
		commandsOf(c).set(func() { commandsOf(c).order[0].members = true })
		agent.must(halt(computerScope, roleAgent))
		synctest.Wait()
		c.Sleep()
		time.Sleep(keptEnded - time.Minute)
		synctest.Wait()
		require.Equal(t, []int32{sigTerm, sigCont}, commandsOf(c).signals(0))
		c.Wake()
		time.Sleep(retry)
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm, sigCont, sigKill}, commandsOf(c).signals(0))
	})
}
