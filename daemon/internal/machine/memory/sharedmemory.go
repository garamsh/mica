package memory

import (
	"errors"
	"maps"
	"os"
	"slices"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// SharedMemory is an in-memory machine.SharedMemory. Its steps are "dir",
// "make", "open", "remove", "release" and "list".
type SharedMemory struct {
	Failures
	mu   sync.Mutex
	dirs map[machine.MachineID]uint64
	made int
}

// NewSharedMemory returns one that holds nothing.
func NewSharedMemory() *SharedMemory { return &SharedMemory{dirs: map[machine.MachineID]uint64{}} }

var _ machine.SharedMemory = (*SharedMemory)(nil)

// Dir implements machine.SharedMemory.
func (m *SharedMemory) Dir(id machine.MachineID) (string, error) {
	if err := m.Enter("dir"); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dirs[id] = 0
	return "/shared-memory/" + string(id), nil
}

// Make implements machine.SharedMemory.
func (m *SharedMemory) Make(id machine.MachineID, _ machine.User, sizeBytes uint64) error {
	if err := m.Enter("make"); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.dirs[id]; !ok {
		return machine.ErrSharedMemoryLost
	}
	m.dirs[id] = sizeBytes
	m.made++
	return nil
}

// Open implements machine.SharedMemory: a new empty file of the memory's size.
func (m *SharedMemory) Open(id machine.MachineID) (*os.File, error) {
	if err := m.Enter("open"); err != nil {
		return nil, err
	}
	size := m.Size(id)
	if size == 0 {
		return nil, machine.ErrSharedMemoryLost
	}
	fd, err := unix.MemfdCreate("shared memory", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "shared memory")
	if err := f.Truncate(int64(size)); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

// Remove implements machine.SharedMemory.
func (m *SharedMemory) Remove(id machine.MachineID) error {
	if err := m.Enter("remove"); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.dirs[id]; ok {
		m.dirs[id] = 0
	}
	return nil
}

// Release implements machine.SharedMemory.
func (m *SharedMemory) Release(id machine.MachineID) error {
	if err := m.Enter("release"); err != nil {
		return err
	}
	m.Lose(id)
	return nil
}

// List implements machine.SharedMemory.
func (m *SharedMemory) List() ([]machine.MachineID, error) {
	if err := m.Enter("list"); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.dirs)), nil
}

// Lose forgets the Machine's directory, as a micad does that starts again
// without the mounts of the one before it.
func (m *SharedMemory) Lose(id machine.MachineID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.dirs, id)
}

// Size is the size of the Machine's memory, zero for none.
func (m *SharedMemory) Size(id machine.MachineID) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dirs[id]
}

// Made is how often memory was made.
func (m *SharedMemory) Made() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.made
}
