package cloudhypervisor

import (
	"context"
	"path/filepath"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// sharedMemoryID names the device of a Machine's shared memory in its VMM.
const sharedMemoryID = "shared_memory"

// sharedMemoryFrom is the lowest version of Cloud Hypervisor that is given shared memory.
const sharedMemoryFrom = "54.1"

// AttachSharedMemory implements machine.Driver. It is a virtio-pmem device over the file, added to
// the running VMM (PUT /vm.add-pmem).
func (d *Driver) AttachSharedMemory(ctx context.Context, id machine.MachineID) error {
	c, err := d.api(id)
	if err != nil {
		return err
	}
	return c.do(ctx, "PUT", "/vm.add-pmem", map[string]any{
		"id": sharedMemoryID, "file": filepath.Join(machine.InSharedDir, machine.SharedMemoryFile),
	}, nil)
}

// DetachSharedMemory implements machine.Driver. It asks for the device's removal and waits for the
// guest to eject it, as DetachDisk does and for its reasons.
func (d *Driver) DetachSharedMemory(ctx context.Context, id machine.MachineID) error {
	c, err := d.api(id)
	if err != nil {
		return err
	}
	info, err := c.info(ctx)
	if err != nil {
		return err
	}
	if info.configuresSharedMemory() {
		if err := c.do(ctx, "PUT", "/vm.remove-device", map[string]string{"id": sharedMemoryID}, nil); err != nil {
			return err
		}
	}
	return awaitEjected(ctx, c, sharedMemoryID)
}

// HasSharedMemory implements machine.Driver. The VMM drops a device from its configuration when its
// removal is asked for and from its device tree when the guest has ejected it, so either is enough.
func (d *Driver) HasSharedMemory(ctx context.Context, id machine.MachineID) (bool, error) {
	c, err := d.api(id)
	if err != nil {
		return false, err
	}
	info, err := c.info(ctx)
	if err != nil {
		return false, err
	}
	_, held := info.Tree[sharedMemoryID]
	return held || info.configuresSharedMemory(), nil
}
