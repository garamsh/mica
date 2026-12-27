package cloudhypervisor

import (
	"context"
	"path/filepath"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// sharedMemoryID names the device of a Machine's shared memory in its VMM.
const sharedMemoryID = "shared_memory"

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
	has, err := d.HasSharedMemory(ctx, id)
	if err != nil {
		return err
	}
	if has {
		if err := c.do(ctx, "PUT", "/vm.remove-device", map[string]string{"id": sharedMemoryID}, nil); err != nil {
			return err
		}
	}
	return awaitEjected(ctx, c, sharedMemoryID)
}

// HasSharedMemory implements machine.Driver. It reads the VMM's own configuration.
func (d *Driver) HasSharedMemory(ctx context.Context, id machine.MachineID) (bool, error) {
	c, err := d.api(id)
	if err != nil {
		return false, err
	}
	var info struct {
		Config struct {
			Pmem []struct {
				ID string `json:"id"`
			} `json:"pmem"`
		} `json:"config"`
	}
	if err := c.do(ctx, "GET", "/vm.info", nil, &info); err != nil {
		return false, err
	}
	for _, have := range info.Config.Pmem {
		if have.ID == sharedMemoryID {
			return true, nil
		}
	}
	return false, nil
}
