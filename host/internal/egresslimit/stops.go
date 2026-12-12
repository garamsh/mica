package egresslimit

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"sync"

	"github.com/garamsh/mvmd/lib/atomicfile"
)

// Stops are the stops the host made, by microVM, kept in File across restarts so a stop's reason
// reaches orch even when hostd restarts before orch reads it.
type Stops struct {
	file string
	mu   sync.Mutex
	m    map[string]Stop
}

// OpenStops reads file, when it exists; empty keeps the stops in memory only.
func OpenStops(file string) (*Stops, error) {
	s := &Stops{file: file, m: map[string]Stop{}}
	if file == "" {
		return s, nil
	}
	raw, err := os.ReadFile(file)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, err
	}
	if err := json.Unmarshal(raw, &s.m); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return s, nil
}

// Get is the stop of the microVM name, if the host made one it still keeps.
func (s *Stops) Get(name string) (Stop, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.m[name]
	return st, ok
}

// Put keeps the stop of name.
func (s *Stops) Put(name string, st Stop) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.m)
	next[name] = st
	return s.save(next)
}

// Clear forgets the stop of name: the microVM was started, made again or deleted.
func (s *Stops) Clear(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[name]; !ok {
		return nil
	}
	next := maps.Clone(s.m)
	delete(next, name)
	return s.save(next)
}

// Keep forgets the stop of each microVM keep does not report, as one that no longer exists or runs.
func (s *Stops) Keep(keep func(name string) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.m)
	maps.DeleteFunc(next, func(name string, _ Stop) bool { return !keep(name) })
	if len(next) == len(s.m) {
		return nil
	}
	return s.save(next)
}

func (s *Stops) save(next map[string]Stop) error {
	if s.file != "" {
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if err := atomicfile.Write(s.file, raw, 0o600); err != nil {
			return err
		}
	}
	s.m = next
	return nil
}
