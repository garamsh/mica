package node

import "sync"

// apart runs works side by side, each by the key of what it is on, such as a
// Sandbox, whose works never overlap. The keys bound how many run at once.
type apart[K comparable] struct {
	mu      sync.Mutex
	on      map[K]bool
	running sync.WaitGroup
}

// start runs work, unless key's last one still runs.
func (a *apart[K]) start(key K, work func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.on[key] {
		return
	}
	if a.on == nil {
		a.on = map[K]bool{}
	}
	a.on[key] = true
	a.running.Go(func() {
		defer func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			delete(a.on, key)
		}()
		work()
	})
}

// busy reports whether key's work runs.
func (a *apart[K]) busy(key K) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.on[key]
}

// wait waits for the works running to end.
func (a *apart[K]) wait() { a.running.Wait() }
