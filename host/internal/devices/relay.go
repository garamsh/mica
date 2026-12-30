package devices

import (
	"maps"
	"slices"
	"sync"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

// Relay is the Listener of a computer whose devices are on before anyone uses them. It passes on what
// it is told to the Listener that Tell named last, and the zero one to nobody.
type Relay struct {
	// mu is held while the Listener is told, so that Tell and what comes from the computer keep one
	// order.
	mu sync.Mutex
	to Listener
	up map[string]bool
}

// Tell has to be told from now on, beginning with an Up of each device that is there. nil is nobody.
func (r *Relay) Tell(to Listener) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.to = to
	if to == nil {
		return
	}
	for _, capability := range slices.Sorted(maps.Keys(r.up)) {
		to.Up(capability)
	}
}

func (r *Relay) tell(what func(Listener)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.to != nil {
		what(r.to)
	}
}

// Progressed implements Listener.
func (r *Relay) Progressed(id uint64, applied *driverv1alpha1.Applied) {
	r.tell(func(to Listener) { to.Progressed(id, applied) })
}

// Ended implements Listener.
func (r *Relay) Ended(e End) { r.tell(func(to Listener) { to.Ended(e) }) }

// State implements Listener.
func (r *Relay) State(capability string, e *driverv1alpha1.DriverEvent) {
	r.tell(func(to Listener) { to.State(capability, e) })
}

// WentNeutral implements Listener.
func (r *Relay) WentNeutral(capability string) {
	r.tell(func(to Listener) { to.WentNeutral(capability) })
}

// Down implements Listener.
func (r *Relay) Down(capability string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.up, capability)
	if r.to != nil {
		r.to.Down(capability)
	}
}

// Up implements Listener.
func (r *Relay) Up(capability string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.up == nil {
		r.up = map[string]bool{}
	}
	r.up[capability] = true
	if r.to != nil {
		r.to.Up(capability)
	}
}

// Resized implements Listener.
func (r *Relay) Resized(size *monitorv1alpha1.Size) {
	r.tell(func(to Listener) { to.Resized(size) })
}
