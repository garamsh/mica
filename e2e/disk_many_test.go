//go:build e2e_real

package e2e_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// A running Machine takes disk after disk, and its guest writes in each of them: the VMM's
// limits have room for the threads of the disks that it did not start with.
func TestE2E_ARunningMachineTakesManyDisks(t *testing.T) {
	const disks = 20
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	n.arm(t)
	n.runMachine(t, ctx, createRequest("many", n.pullEntry(t, "many", []string{"pwd"}).Digest))

	for i := range disks {
		id := fmt.Sprintf("disk-%d", i)
		_, err := n.client.CreateDisk(ctx, &v1alpha2.CreateDiskRequest{DiskId: id, RequestId: "create-" + id, SizeBytes: 64 << 20, Filesystem: v1alpha2.Filesystem_FILESYSTEM_EXT4})
		require.NoError(t, err)
		attaching, stop := context.WithTimeout(ctx, time.Minute)
		_, err = n.client.AttachDisk(attaching, &v1alpha2.AttachDiskRequest{MachineId: "many", Disk: &v1alpha2.DiskAttachment{DiskId: id, MountPath: "/" + id}})
		stop()
		require.NoError(t, err, "disk %d of %d", i+1, disks)
	}
	for i := range disks {
		path := fmt.Sprintf("/disk-%d", i)
		out, code := n.exec(t, ctx, "many", fmt.Sprintf("check-%d", i), "/bin/entry", "mount-check-once", path)
		require.Equal(t, int32(0), code, "%s: %s", path, out)
		assert.Equal(t, "path="+path+" mounted=true ext4=true writable=true\n", out)
	}
}
