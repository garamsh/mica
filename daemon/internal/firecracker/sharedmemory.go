package firecracker

import (
	"context"
	"path/filepath"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// sharedMemoryID names the device of a Machine's shared memory in its VMM.
const sharedMemoryID = "shared_memory"

// AttachSharedMemory implements machine.Driver. It is a virtio-pmem device over the file, added to
// the running VMM (PUT /pmem/{id}). As with a disk, v1.17.0 tells the guest nothing: the guest sees
// the device when it rescans its PCI bus (docs/device-hotplug.md).
func (d *Driver) AttachSharedMemory(ctx context.Context, id machine.MachineID) error {
	c, err := d.api(id)
	if err != nil {
		return err
	}
	return c.do(ctx, "PUT", "/pmem/"+sharedMemoryID, map[string]any{
		"id": sharedMemoryID, "path_on_host": filepath.Join(machine.InSharedDir, machine.SharedMemoryFile), "root_device": false, "read_only": false,
	}, nil)
}

// DetachSharedMemory implements machine.Driver. The guest must have released the device first, as a
// disk (DetachDisk).
func (d *Driver) DetachSharedMemory(ctx context.Context, id machine.MachineID) error {
	c, err := d.api(id)
	if err != nil {
		return err
	}
	return c.do(ctx, "DELETE", "/pmem/"+sharedMemoryID, nil, nil)
}

// HasSharedMemory implements machine.Driver. It reads the VMM's own configuration.
func (d *Driver) HasSharedMemory(ctx context.Context, id machine.MachineID) (bool, error) {
	c, err := d.api(id)
	if err != nil {
		return false, err
	}
	var config struct {
		Pmem []struct {
			ID string `json:"id"`
		} `json:"pmem"`
	}
	if err := c.do(ctx, "GET", "/vm/config", nil, &config); err != nil {
		return false, err
	}
	for _, have := range config.Pmem {
		if have.ID == sharedMemoryID {
			return true, nil
		}
	}
	return false, nil
}
