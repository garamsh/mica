package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/garamsh/mica/lib/atomicfile"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

// Store keeps what of a computer outlives the program that serves it: who halted it, and its
// processes, which a halt after a restart has to reach.
type Store interface {
	// Load answers what was saved last, or nothing when nothing was.
	Load() ([]byte, error)
	// Save replaces what was saved. Once it returned, Load answers data also after a crash.
	Save(data []byte) error
}

// KeepHalt has the computer of to be halted, or not, as the one of from was. It changes nothing where
// nothing was saved of that one.
func KeepHalt(from, to Store) error {
	was, err := load(from)
	if err != nil || was == nil {
		return err
	}
	is, err := load(to)
	if err != nil {
		return err
	}
	if is == nil {
		is = &savedComputer{Version: savedVersion}
	}
	if was.HaltedBy == is.HaltedBy {
		return nil
	}
	is.HaltedBy = was.HaltedBy
	data, err := json.Marshal(is)
	if err != nil {
		return fmt.Errorf("encode the computer: %w", err)
	}
	return to.Save(data)
}

// load answers the computer that store holds, or nil when it holds none.
func load(store Store) (*savedComputer, error) {
	data, err := store.Load()
	if err != nil {
		return nil, fmt.Errorf("load the computer: %w", err)
	}
	if data == nil {
		return nil, nil
	}
	saved := &savedComputer{}
	if err := json.Unmarshal(data, saved); err != nil {
		return nil, fmt.Errorf("decode the saved computer: %w", err)
	}
	if saved.Version != savedVersion {
		return nil, fmt.Errorf("the saved computer has the format %d, not %d", saved.Version, savedVersion)
	}
	return saved, nil
}

type fileStore string

// NewFileStore keeps a computer in the file at path, whose directory exists.
func NewFileStore(path string) Store { return fileStore(path) }

func (f fileStore) Load() ([]byte, error) {
	data, err := os.ReadFile(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

func (f fileStore) Save(data []byte) error { return atomicfile.Write(string(f), data, 0o600) }

// savedVersion is the format of what is saved. What another one says is not guessed at. The numbers of
// the contract's enums and what digest answers for a start are part of the format: a change of either,
// by a new protobuf encoder too, needs another version.
const savedVersion = 1

type savedComputer struct {
	Version   int                   `json:"version"`
	HaltedBy  computerv1alpha1.Role `json:"haltedBy,omitempty"`
	Processes []savedProcess        `json:"processes,omitempty"`
}

type savedProcess struct {
	ID         string                     `json:"id"`
	Container  string                     `json:"container,omitempty"`
	Caller     string                     `json:"caller"`
	Actor      string                     `json:"actor,omitempty"`
	Key        string                     `json:"key"`
	Digest     []byte                     `json:"digest"`
	Role       computerv1alpha1.Role      `json:"role"`
	EndOfLife  computerv1alpha1.EndOfLife `json:"endOfLife"`
	TakesInput bool                       `json:"takesInput,omitempty"`
	Stopping   bool                       `json:"stopping,omitempty"`
	End        *savedEnd                  `json:"end,omitempty"`
}

// savedEnd is how a command ended, which the guest need not know any more after a restart.
type savedEnd struct {
	Code      int32     `json:"code"`
	Signal    int32     `json:"signal,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	EndOffset uint64    `json:"endOffset,omitempty"`
	At        time.Time `json:"at"`
	// Ran is false for a command that did not start.
	Ran bool `json:"ran,omitempty"`
}

// changed records that what is saved is no longer what the computer is. It is called with the
// computer locked, and the saving follows apart from the caller.
func (c *Computer) changed() {
	c.changes++
	select {
	case c.dirty <- struct{}{}:
	default:
	}
}

// persist returns once every change made before it was called is saved. Callers that wait share one
// save, so that one waits for no more than the save under way and one after it. It is called with
// the computer unlocked.
func (c *Computer) persist() error {
	c.mu.Lock()
	want := c.changes
	c.mu.Unlock()
	c.saving.Lock()
	defer c.saving.Unlock()
	if c.saved >= want {
		return nil
	}
	if c.sealed {
		return ErrClosed
	}
	c.mu.Lock()
	saved, at := c.snapshot(), c.changes
	c.mu.Unlock()
	data, err := json.Marshal(saved)
	if err != nil {
		return fmt.Errorf("encode the computer: %w", err)
	}
	if err := c.store.Save(data); err != nil {
		return fmt.Errorf("save the computer: %w", err)
	}
	c.saved = at
	return nil
}

// seal saves the computer a last time. A save that fails here leaves what was saved before, which
// ends more rather than less.
func (c *Computer) seal() {
	if err := c.persist(); err != nil {
		c.log.Error("the last state of a computer's sessions is not saved", "error", err)
	}
	c.saving.Lock()
	defer c.saving.Unlock()
	c.sealed = true
}

// save persists what changed until the computer ends, again after a failure.
func (c *Computer) save() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.dirty:
		}
		for failed := false; ; failed = true {
			err := c.persist()
			if err == nil {
				break
			}
			if !failed {
				c.log.Error("a computer's halt and processes are not saved, which is tried again", "error", err)
			}
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(retry):
			}
		}
	}
}

func (c *Computer) snapshot() savedComputer {
	saved := savedComputer{Version: savedVersion, HaltedBy: c.haltedBy}
	for _, p := range c.procs {
		s := savedProcess{
			ID: p.ref.ID, Container: p.ref.Container, Caller: p.owner.name, Actor: p.owner.actor, Key: p.key,
			Digest: p.digest[:], Role: p.role, EndOfLife: p.endOfLife, TakesInput: p.takesInput, Stopping: p.stopping && !p.gone,
		}
		if e := p.end; e != nil {
			s.End = &savedEnd{Code: e.GetCode(), Signal: e.GetSignal(), Reason: e.GetReason(), EndOffset: e.GetEndOffset(), At: p.ended, Ran: p.started}
		}
		saved.Processes = append(saved.Processes, s)
	}
	return saved
}

// restore takes up what was saved. Every session is over by now, so what ended with a lease is
// ended once the computer wakes, and so is what was being ended and what an agent's halt reaches
// (CC-27).
func (c *Computer) restore() error {
	saved, err := load(c.store)
	if err != nil || saved == nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.haltedBy = saved.HaltedBy
	over := &Session{c: c, ended: true}
	for _, r := range saved.Processes {
		p := &process{
			ref: ProcessRef{ID: r.ID, Container: r.Container}, owner: caller{name: r.Caller, actor: r.Actor},
			key: r.Key, role: r.Role, endOfLife: r.EndOfLife, takesInput: r.TakesInput, inputUnknown: r.TakesInput && r.End == nil,
			starter: over, started: r.End == nil || r.End.Ran, restored: true, reached: map[*Session]*lease{},
		}
		if len(r.Digest) != sha256.Size {
			return fmt.Errorf("the saved process %s has no digest", r.ID)
		}
		copy(p.digest[:], r.Digest)
		c.procs[p.ref.ID] = p
		if e := r.End; e != nil {
			p.end = &computerv1alpha1.ProcessEnd{Code: e.Code, Signal: e.Signal, Reason: e.Reason, EndOffset: e.EndOffset}
			p.ended, p.next = e.At, e.EndOffset
			c.dropLater(p)
		} else {
			c.processes.Adopt(p.ref)
		}
		if r.Stopping || r.EndOfLife == computerv1alpha1.EndOfLife_END_OF_LIFE_LEASE ||
			(c.haltedBy != computerv1alpha1.Role_ROLE_UNSPECIFIED && r.Role == roleAgent) {
			c.stopProcess(p)
		}
		if p.inputUnknown {
			p.learned = make(chan struct{})
			go c.learnInput(p)
		}
		if p.end == nil {
			go c.follow(p)
		}
	}
	return nil
}

// learnInput asks how much input a restored command took and whether it was ended, until the guest
// says or the command is no longer one to write to.
func (c *Computer) learnInput(p *process) {
	defer close(p.learned)
	for {
		ctx, cancel := context.WithTimeout(c.ctx, signalTimeout)
		taken, closed, err := c.processes.InputTaken(ctx, p.ref)
		cancel()
		c.mu.Lock()
		if err == nil {
			p.sent, p.taken, p.endTaken, p.inputUnknown = taken, taken, closed, false
		}
		done := err == nil || p.end != nil
		c.mu.Unlock()
		if done {
			return
		}
		if c.again(c.ctx, err); c.ctx.Err() != nil {
			return
		}
	}
}
