//go:build e2e_real

package e2e_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// A node configured with two kernel names lists both in its runtime info, the default marked,
// each with the digest of its own file (ADR 0045).
func TestE2E_RuntimeInfoListsTheKernelsTheNodeOffers(t *testing.T) {
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	info, err := n.client.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)

	digests := map[string]string{}
	for _, k := range info.GetKernels() {
		digests[k.GetName()] = k.GetDigest()
		assert.Equal(t, k.GetName() == "default", k.GetIsDefault(), "only the default is marked: %q", k.GetName())
	}
	assert.Equal(t, map[string]string{"default": os.Getenv(envKernelSHA), "alternate": n.alternateKernelSHA}, digests)
}

// A Machine created with the name that is not the default records that name and boots the file it
// maps to, and one created with no name records and boots the default. The record is the daemon's
// and the guest's own report of the kernel it runs is not: the alternate file differs from the
// default in the version its kernel reports, so each guest's answer says which file booted.
func TestE2E_AMachineCreatedWithANamedKernelBootsAndReportsIt(t *testing.T) {
	n := startNode(t)
	n.arm(t)
	pulled := n.pullBootable(t, "bootable")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	named := createRequest("named", pulled.Digest)
	named.Kernel = "alternate"
	_, err := n.client.CreateMachine(ctx, named)
	require.NoError(t, err)
	created, err := n.client.CreateMachine(ctx, createRequest("plain", pulled.Digest))
	require.NoError(t, err)
	assert.Equal(t, "default", created.Machine.Kernel, "a Create that names no kernel records the default")
	started := map[string]*v1alpha2.Machine{}
	for _, id := range []string{"named", "plain"} {
		resp, err := n.client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: id})
		require.NoError(t, err)
		require.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, resp.Machine.State)
		started[id] = resp.Machine
	}
	assert.Equal(t, "alternate", started["named"].Kernel)
	assert.Equal(t, n.alternateKernelSHA, started["named"].KernelDigest)
	assert.Equal(t, "default", started["plain"].Kernel)
	assert.Equal(t, os.Getenv(envKernelSHA), started["plain"].KernelDigest)

	plain := n.kernelVersion(t, ctx, "plain", "uname-plain")
	require.True(t, strings.HasPrefix(plain, "#1 SMP "), "the default kernel reports its own version: %q", plain)
	assert.Equal(t, "#2"+strings.TrimPrefix(plain, "#1"), n.kernelVersion(t, ctx, "named", "uname-named"), "the guest of the Machine that names alternate runs the alternate file")
}

// kernelVersion is the version the kernel a Machine's guest runs reports.
func (n *node) kernelVersion(t *testing.T, ctx context.Context, machine, execID string) string {
	t.Helper()
	out, code := n.exec(t, ctx, machine, execID, "/bin/entry", "uname")
	require.Equal(t, int32(0), code)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 2, "the guest's release and version: %q", out)
	return lines[1]
}

// replaceKernel rewrites the node's configuration to name one kernel, for the Machines as "default"
// and for the converter, as an upgrade does whose image carries another kernel. It is read at the
// daemon's next start.
func (n *node) replaceKernel(t *testing.T, path, sha256 string) {
	t.Helper()
	raw, err := os.ReadFile(n.configFile)
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, json.Unmarshal(raw, &config))
	section, ok := config[driver.section].(map[string]any)
	require.True(t, ok, "the configuration's %s section", driver.section)
	section["kernels"] = map[string]any{"default": map[string]any{"path": path, "sha256": sha256}}
	conversion, ok := config["conversion"].(map[string]any)
	require.True(t, ok, "the configuration's conversion section")
	conversion["kernel"], conversion["kernel_sha256"] = path, sha256
	raw, err = json.Marshal(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(n.configFile, raw, 0o600))
}

// A Machine suspended before an upgrade that changed the node's kernel is restored after it
// (ADR 0209). The upgraded node offers one kernel, another file under the same name, and the file
// the guest booted is deleted from the host, so nothing of the restored Machine's life can read it:
// its guest runs on the old kernel, is snapshotted again and restored a second time, and a stop and
// a start boot the kernel the node offers, which the Machine then records.
func TestE2E_ASnapshotIsRestoredOnANodeThatNoLongerOffersItsKernel(t *testing.T) {
	n := startNode(t)
	n.arm(t)
	pulled := n.pullBootable(t, "upgraded")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	oldSHA, newSHA := os.Getenv(envKernelSHA), n.alternateKernelSHA
	inputs := filepath.Join(n.work, "inputs")

	n.runMachine(t, ctx, createRequest("origin", pulled.Digest))
	old := n.kernelVersion(t, ctx, "origin", "uname-origin")
	require.True(t, strings.HasPrefix(old, "#1 SMP "), "the origin runs the kernel of before the upgrade: %q", old)
	const bootID = "/proc/sys/kernel/random/boot_id"
	boot := n.guestFile(t, ctx, "origin", "boot-origin", bootID)
	n.snapshotAndDelete(t, ctx, "origin", "before")

	n.stopDaemon()
	n.replaceKernel(t, filepath.Join(inputs, "alternate-vmlinux"), newSHA)
	require.NoError(t, os.Remove(filepath.Join(inputs, filepath.Base(os.Getenv(envKernel)))))
	n.startDaemon()
	n.arm(t)
	info, err := n.client.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	require.Len(t, info.GetKernels(), 1)
	require.Equal(t, newSHA, info.GetKernels()[0].GetDigest(), "the node offers the new kernel alone")

	restore := func(id, snapshot string) {
		restored, err := n.client.RestoreMachine(ctx, &v1alpha2.RestoreMachineRequest{MachineId: id, RequestId: "restore-" + id, SnapshotId: snapshot})
		require.NoError(t, err)
		assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, restored.Machine.State)
		assert.Equal(t, oldSHA, restored.Machine.KernelDigest, "%s records the kernel in its memory", id)
		assert.Equal(t, "default", restored.Machine.Kernel)
		assert.Equal(t, old, n.kernelVersion(t, ctx, id, "uname-"+id), "the guest of %s runs on the kernel it was saved with", id)
		assert.Equal(t, boot, n.guestFile(t, ctx, id, "boot-"+id, bootID), "the guest of %s was restored, not booted", id)
	}
	restore("woken", "before")
	n.snapshotAndDelete(t, ctx, "woken", "after")
	restore("again", "after")

	_, err = n.client.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: "again", GracePeriod: durationpb.New(10 * time.Second)})
	require.NoError(t, err)
	started, err := n.client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "again"})
	require.NoError(t, err)
	assert.Equal(t, newSHA, started.Machine.KernelDigest, "a start records the kernel it booted")
	assert.Equal(t, "#2"+strings.TrimPrefix(old, "#1"), n.kernelVersion(t, ctx, "again", "uname-restarted"), "a start boots the kernel the node offers")
	assert.NotEqual(t, boot, n.guestFile(t, ctx, "again", "boot-restarted", bootID), "control: a start is another boot")
	_, err = n.client.SnapshotMachine(ctx, &v1alpha2.SnapshotMachineRequest{SnapshotId: "booted", RequestId: "snapshot-booted", MachineId: "again"})
	require.NoError(t, err)
	digests := map[string]string{}
	for _, s := range n.listedSnapshots(t, ctx) {
		digests[s.GetId()] = s.GetKernelDigest()
	}
	assert.Equal(t, map[string]string{"before": oldSHA, "after": oldSHA, "booted": newSHA}, digests, "each snapshot records the kernel in its memory")
}

// snapshotAndDelete saves a Machine as a suspend does: it is snapshotted, stopped at once and
// deleted.
func (n *node) snapshotAndDelete(t *testing.T, ctx context.Context, machine, snapshot string) {
	t.Helper()
	_, err := n.client.SnapshotMachine(ctx, &v1alpha2.SnapshotMachineRequest{SnapshotId: snapshot, RequestId: "snapshot-" + snapshot, MachineId: machine})
	require.NoError(t, err)
	_, err = n.client.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: machine, GracePeriod: durationpb.New(0)})
	require.NoError(t, err)
	_, err = n.client.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: machine})
	require.NoError(t, err)
}
