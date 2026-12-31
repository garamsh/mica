package memory_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/machine/memory"
)

func TestGuest_FindsADiskByItsBeingTheOneNewDevice(t *testing.T) {
	ctx := context.Background()
	driver, guest := memory.NewDriver(machine.DriverInfo{}), memory.NewGuest(0)
	guest.SeesDrivesOf(driver)
	find := func(disk machine.DiskID) error {
		return guest.FindDisk(ctx, "m", machine.DiskAttachment{Disk: disk})
	}
	require.ErrorContains(t, find("a"), "no unaccounted")
	for _, disk := range []machine.DiskID{"a", "b"} {
		require.NoError(t, driver.AttachDisk(ctx, "m", machine.BlockDevice{Disk: disk}))
	}
	require.ErrorContains(t, find("b"), "more than one unaccounted")

	require.NoError(t, driver.DetachDisk(ctx, "m", "b"))
	require.NoError(t, find("b"))
	assert.Equal(t, machine.DiskID("a"), guest.TookFor("m", "b"), "the one new device is taken, whichever it is")
	require.ErrorContains(t, find("a"), "no unaccounted", "its device is taken")
	require.NoError(t, driver.AttachDisk(ctx, "m", machine.BlockDevice{Disk: "c"}))
	require.NoError(t, find("b"), "a disk that was found is not looked for")
}
