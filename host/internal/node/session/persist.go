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

type savedComputer struct {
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

// save persists what changed until the computer ends, again after a failure.
func (c *Computer) save() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.dirty:
		}
		for c.persist() != nil {
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(retry):
			}
		}
	}
}

func (c *Computer) snapshot() savedComputer {
	saved := savedComputer{HaltedBy: c.haltedBy}
	for _, p := range c.procs {
		saved.Processes = append(saved.Processes, savedProcess{
			ID: p.ref.ID, Container: p.ref.Container, Caller: p.owner.name, Actor: p.owner.actor, Key: p.key,
			Digest: p.digest[:], Role: p.role, EndOfLife: p.endOfLife, TakesInput: p.takesInput, Stopping: p.stopping,
		})
	}
	return saved
}

// restore takes up what was saved. Every session is over by now, so what ended with a lease is
// ended, and so is what was being ended and what an agent's halt reaches (CC-27).
func (c *Computer) restore() error {
	data, err := c.store.Load()
	if err != nil {
		return fmt.Errorf("load the computer: %w", err)
	}
	if data == nil {
		return nil
	}
	var saved savedComputer
	if err := json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("decode the saved computer: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.haltedBy = saved.HaltedBy
	over := &Session{c: c, ended: true}
	for _, r := range saved.Processes {
		p := &process{
			ref: ProcessRef{ID: r.ID, Container: r.Container}, owner: caller{name: r.Caller, actor: r.Actor},
			key: r.Key, role: r.Role, endOfLife: r.EndOfLife, takesInput: r.TakesInput, inputUnknown: r.TakesInput,
			starter: over, started: true, reached: map[*Session]*lease{},
		}
		if len(r.Digest) != sha256.Size {
			return fmt.Errorf("the saved process %s has no digest", r.ID)
		}
		copy(p.digest[:], r.Digest)
		c.procs[p.ref.ID] = p
		c.processes.Adopt(p.ref)
		if r.Stopping || r.EndOfLife == computerv1alpha1.EndOfLife_END_OF_LIFE_LEASE ||
			(c.haltedBy != computerv1alpha1.Role_ROLE_UNSPECIFIED && r.Role == roleAgent) {
			c.stopProcess(p)
		}
		if p.inputUnknown {
			go c.learnInput(p)
		}
		go c.follow(p)
	}
	return nil
}

// learnInput asks how much input a restored command took, until the guest says or the command is
// no longer one to write to.
func (c *Computer) learnInput(p *process) {
	for {
		ctx, cancel := context.WithTimeout(c.ctx, signalTimeout)
		taken, err := c.processes.InputTaken(ctx, p.ref)
		cancel()
		c.mu.Lock()
		if err == nil {
			p.sent, p.taken, p.inputUnknown = taken, taken, false
		}
		done := err == nil || p.end != nil
		c.mu.Unlock()
		if done {
			return
		}
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}
