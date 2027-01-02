//go:build e2e_real

package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// workspace is where the tests' containers mount the claim.
const workspace = "/workspace"

// claim is a PersistentVolumeClaim of the test: an ext4 volume on a device of its own, mounted once
// for the node as a CSI driver stages it, and bound below each Pod's directory as the kubelet
// publishes it. micad is given the second path.
type claim struct {
	n      *node
	name   string
	backed string
	staged string
}

// newClaim makes and stages an empty claim of the given size.
func newClaim(t *testing.T, n *node, name string, bytes int64) *claim {
	t.Helper()
	c := &claim{n: n, name: name, backed: filepath.Join(n.work, name+".volume"), staged: filepath.Join(n.work, "staged-"+name)}
	require.NoError(t, os.Mkdir(c.staged, 0o755))
	// The mount is undone when the test ends early; a claim released before has none.
	t.Cleanup(func() { _ = exec.Command("umount", "-l", c.staged).Run() })
	hostRun(t, "truncate", "-s", strconv.FormatInt(bytes, 10), c.backed)
	hostRun(t, mkfsExt4(), "-q", "-F", "-m", "0", c.backed)
	hostRun(t, "mount", "-o", "loop", c.backed, c.staged)
	return c
}

func hostRun(t *testing.T, command ...string) string {
	t.Helper()
	out, err := exec.Command(command[0], command[1:]...).CombinedOutput()
	require.NoError(t, err, "%s: %s", strings.Join(command, " "), out)
	return strings.TrimSpace(string(out))
}

// publish mounts the claim for the Pod and returns where.
func (c *claim) publish(t *testing.T, pod string) string {
	t.Helper()
	at := filepath.Join(c.n.work, "kubelet", "pods", pod, "volumes", "kubernetes.io~csi", c.name, "mount")
	require.NoError(t, os.MkdirAll(at, 0o755))
	hostRun(t, "mount", "--bind", c.staged, at)
	t.Cleanup(func() { _ = exec.Command("umount", "-l", at).Run() })
	return at
}

// release unmounts the claim everywhere, as the kubelet and the driver do once its Pods are gone,
// and requires that nothing on the node holds its filesystem then: a mount namespace that kept a
// copy of the mount keeps the volume's device busy, and the volume cannot move to another node.
func (c *claim) release(t *testing.T, at ...string) {
	t.Helper()
	for _, path := range append(at, c.staged) {
		hostRun(t, "umount", path)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		device := hostRun(t, "losetup", "--associated", c.backed)
		if device == "" {
			return
		}
		require.True(t, time.Now().Before(deadline), "the volume's device is still in use: %s", device)
		time.Sleep(100 * time.Millisecond)
	}
}

// grow makes the volume larger, as a driver does under a mounted claim.
func (c *claim) grow(t *testing.T, bytes int64) {
	t.Helper()
	hostRun(t, "truncate", "-s", strconv.FormatInt(bytes, 10), c.backed)
	device := hostRun(t, "losetup", "--noheadings", "--output", "NAME", "--associated", c.backed)
	hostRun(t, "losetup", "--set-capacity", device)
	hostRun(t, "resize2fs", device)
}

// entries are the names in the claim's filesystem.
func (c *claim) entries(t *testing.T) []string {
	t.Helper()
	read, err := os.ReadDir(c.staged)
	require.NoError(t, err)
	var names []string
	for _, e := range read {
		names = append(names, e.Name())
	}
	return names
}

func claimVolume(at string, bytes uint64) *v1alpha2.Volume {
	return &v1alpha2.Volume{Name: "work", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_CLAIM, HostPath: at, SizeBytes: bytes}
}

func claimPod(id string, volumes ...*v1alpha2.Volume) *v1alpha2.CreateMachineRequest {
	req := createRequest(id, "")
	req.Pod = &v1alpha2.PodForm{Volumes: volumes}
	return req
}

// runClaimPod runs the Pod id as a VM with the claim volume and the container "main" of the image,
// which mounts it at workspace and at each of the other mounts.
func (n *node) runClaimPod(t *testing.T, ctx context.Context, id, image string, volume *v1alpha2.Volume, mounts ...*v1alpha2.ContainerMount) {
	t.Helper()
	n.runMachine(t, ctx, claimPod(id, volume))
	n.startMain(t, ctx, id, image, mounts...)
}

// startMain starts the container "main" of the image in the VM id, with the volume "work" at
// workspace and the other mounts.
func (n *node) startMain(t *testing.T, ctx context.Context, id, image string, mounts ...*v1alpha2.ContainerMount) {
	t.Helper()
	_, err := n.client.CreateContainer(ctx, &v1alpha2.CreateContainerRequest{
		MachineId: id, RequestId: "create-main", Name: "main", KubernetesName: "main", ImageDigest: image,
		Command: []string{"/bin/entry", "wait"},
		Mounts:  append([]*v1alpha2.ContainerMount{{Volume: "work", Path: workspace}}, mounts...),
	})
	require.NoError(t, err)
	startCtx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	_, err = n.client.StartContainer(startCtx, &v1alpha2.StartContainerRequest{MachineId: id, Name: "main"})
	require.NoError(t, err)
}

// inContainer runs testdata/entry in the container and returns its output and the record that ends it.
func (n *node) inContainer(ctx context.Context, machine, container string, command ...string) (string, *v1alpha2.ExecRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	id := fmt.Sprintf("%s-%d", command[0], time.Now().UnixNano())
	if _, err := n.client.Exec(ctx, &v1alpha2.ExecRequest{
		MachineId: machine, Container: container, ExecId: id, RequestId: "exec-" + id, Command: append([]string{"/bin/entry"}, command...),
	}); err != nil {
		return "", nil, err
	}
	stream, err := n.client.ReadExecOutput(ctx, &v1alpha2.ReadExecOutputRequest{MachineId: machine, Container: container, ExecId: id})
	if err != nil {
		return "", nil, err
	}
	var out strings.Builder
	for {
		msg, err := stream.Recv()
		if err != nil {
			return out.String(), nil, err
		}
		out.Write(msg.GetChunk().GetData())
		if record := msg.GetRecord(); record != nil {
			return out.String(), record, nil
		}
	}
}

// inMain is inContainer of "main" for a command that starts, and returns its output and exit code.
func (n *node) inMain(t *testing.T, ctx context.Context, machine string, command ...string) (string, int32) {
	t.Helper()
	out, record, err := n.inContainer(ctx, machine, "main", command...)
	require.NoError(t, err, "%v so far: %q", command, out)
	require.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED.String(), record.GetStatus().String(), "%v: %s", command, record.GetReason())
	return out, record.GetExitCode()
}

// must is inMain of a command that succeeds.
func (n *node) must(t *testing.T, ctx context.Context, machine string, command ...string) string {
	t.Helper()
	out, code := n.inMain(t, ctx, machine, command...)
	require.Zero(t, code, "%v: %s", command, out)
	return out
}

// end stops the VM with the grace and deletes it, as the node agent does when its Pod ends.
func (n *node) end(t *testing.T, ctx context.Context, id string, grace time.Duration) {
	t.Helper()
	_, err := n.client.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: id, GracePeriod: durationpb.New(grace)})
	require.NoError(t, err)
	_, err = n.client.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: id})
	require.NoError(t, err)
}

// suspend pauses the VM, snapshots it and ends it without letting it run again, as the node agent
// does for a Suspended Sandbox.
func (n *node) suspend(t *testing.T, ctx context.Context, id, snapshot string) {
	t.Helper()
	_, err := n.client.PauseMachine(ctx, &v1alpha2.PauseMachineRequest{MachineId: id})
	require.NoError(t, err)
	_, err = n.client.SnapshotMachine(ctx, &v1alpha2.SnapshotMachineRequest{SnapshotId: snapshot, RequestId: "snapshot-" + snapshot, MachineId: id})
	require.NoError(t, err)
	n.end(t, ctx, id, 0)
}

func (n *node) restoreWithClaim(ctx context.Context, id, snapshot, at string) error {
	_, err := n.client.RestoreMachine(ctx, &v1alpha2.RestoreMachineRequest{
		MachineId: id, RequestId: "restore-" + id, SnapshotId: snapshot,
		Claims: []*v1alpha2.ClaimPath{{Volume: "work", HostPath: at}},
	})
	return err
}

func requireStale(t *testing.T, err error) {
	t.Helper()
	volume, ok := v1alpha2.StaleVolume(err)
	require.True(t, ok, "the refusal names the claim volume: %v", err)
	assert.Equal(t, "work", volume)
}

const claimTestBound = 15 * time.Minute

// A claim outlives its Pod: a Pod writes files, directories and links of several modes and owners
// and ends, and the next Pod, whose image runs as another user, reads the same of each and writes
// beside them. A container sees no lost+found, the claim holds the disk image alone, and once the
// Pods are gone the volume's device is free though a VM started while the claim was mounted runs on.
func TestE2E_AClaimOutlivesItsPodAndAChangeOfImage(t *testing.T) {
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), claimTestBound)
	defer cancel()
	n.arm(t)
	first := n.pullEntryAs(t, "claim-first", "0:0", nil)
	second := n.pullEntryAs(t, "claim-second", "4000:4000", nil, layer(file("other", "another image")))
	require.NotEqual(t, first.Digest, second.Digest)
	c := newClaim(t, n, "data", 128<<20)

	one := c.publish(t, "one")
	n.runClaimPod(t, ctx, "one", first.Digest, claimVolume(one, 128<<20))
	assert.Empty(t, n.must(t, ctx, "one", "ls", workspace), "a new claim is empty, without lost+found")
	// Its mounts were copied from the node's while the claim was mounted.
	bystander := n.pullBootable(t, "bystander")
	n.runMachine(t, ctx, createRequest("bystander", bystander.Digest))
	n.must(t, ctx, "one", "make-tree", workspace)
	written := n.must(t, ctx, "one", "list-tree", workspace)
	require.Contains(t, written, "relative Lrwxrwxrwx 1000:1001 -> src/main.go", "%s", written)
	require.Contains(t, written, "src/private/key -rw------- 1000:1001", "%s", written)
	n.end(t, ctx, "one", 30*time.Second)
	hostRun(t, "umount", one)
	assert.ElementsMatch(t, []string{"lost+found", ".mica-volume"}, c.entries(t), "the claim holds the disk alone")

	two := c.publish(t, "two")
	n.runClaimPod(t, ctx, "two", second.Digest, claimVolume(two, 128<<20),
		&v1alpha2.ContainerMount{Volume: "work", Path: "/src", SubPath: "src", ReadOnly: true})
	assert.Equal(t, "another image", n.must(t, ctx, "two", "cat", "/other"), "the Pod runs the other image")
	// The user of the second image may not read the key of uid 1000, so it is listed without it.
	out, code := n.inMain(t, ctx, "two", "list-tree", workspace)
	assert.NotZero(t, code, "uid 4000 read a directory of mode 0700 of uid 1000: %s", out)
	n.must(t, ctx, "two", "append", workspace+"/made-by-4000", "written")
	assert.Equal(t, "mode=0777 uid=0 gid=0\n", n.must(t, ctx, "two", "stat", workspace))
	assert.Equal(t, "package main", n.must(t, ctx, "two", "cat", "/src/main.go"), "a subPath of the claim")
	_, code = n.inMain(t, ctx, "two", "append", "/src/shared/file", "x")
	assert.NotZero(t, code, "a write below a read-only mount")
	n.end(t, ctx, "two", 30*time.Second)
	hostRun(t, "umount", two)

	three := c.publish(t, "three")
	n.runClaimPod(t, ctx, "three", first.Digest, claimVolume(three, 128<<20))
	n.must(t, ctx, "three", "remove", workspace+"/made-by-4000")
	assert.Equal(t, written, n.must(t, ctx, "three", "list-tree", workspace), "every byte, mode, owner and link is as the first Pod left it")
	n.end(t, ctx, "three", 30*time.Second)

	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, n.listed(t, ctx)["bystander"])
	c.release(t, three)
}

// A VM with a claim is suspended with its last writes in the page cache alone. Its snapshot is
// restored at the claim's new path, with memory and disk of one point in time, and is refused
// afterwards, since the restored VM wrote to the disk; and a Pod of another image that boots cold
// after a second suspend finds what was in the page cache, and outdates that snapshot too.
func TestE2E_AVMWithAClaimIsSuspendedAndRestoredOrBootsCold(t *testing.T) {
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), claimTestBound)
	defer cancel()
	n.arm(t)
	image := n.pullEntryAs(t, "suspend-first", "0:0", nil)
	other := n.pullEntryAs(t, "suspend-other", "0:0", nil, layer(file("other", "another image")))
	c := newClaim(t, n, "data", 128<<20)

	one := c.publish(t, "one")
	n.runClaimPod(t, ctx, "one", image.Digest, claimVolume(one, 128<<20))
	_, err := n.client.SnapshotMachine(ctx, &v1alpha2.SnapshotMachineRequest{SnapshotId: "running", RequestId: "snapshot-running", MachineId: "one"})
	require.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, v1alpha2.KindOf(err), "a running VM with a claim: %v", err)
	n.must(t, ctx, "one", "make-tree", workspace)
	written := n.must(t, ctx, "one", "list-tree", workspace)
	n.suspend(t, ctx, "one", "first")
	hostRun(t, "umount", one)

	two := c.publish(t, "two")
	require.NoError(t, n.restoreWithClaim(ctx, "two", "first", two))
	assert.Equal(t, written, n.must(t, ctx, "two", "list-tree", workspace), "the restored VM has the claim")
	// A pause and a wake in memory leave its filesystem writable.
	_, err = n.client.PauseMachine(ctx, &v1alpha2.PauseMachineRequest{MachineId: "two"})
	require.NoError(t, err)
	_, err = n.client.ResumeMachine(ctx, &v1alpha2.ResumeMachineRequest{MachineId: "two"})
	require.NoError(t, err)
	n.must(t, ctx, "two", "append", workspace+"/after", "written after the restore")
	written = n.must(t, ctx, "two", "list-tree", workspace)
	n.suspend(t, ctx, "two", "second")
	hostRun(t, "umount", two)

	three := c.publish(t, "three")
	requireStale(t, n.restoreWithClaim(ctx, "stale", "first", three))
	assert.NotContains(t, n.listed(t, ctx), "stale", "the refused restore made no Machine")

	// The cold boot of the other image, though the second snapshot would still restore.
	n.runClaimPod(t, ctx, "three", other.Digest, claimVolume(three, 128<<20))
	assert.Equal(t, "another image", n.must(t, ctx, "three", "cat", "/other"))
	assert.Equal(t, written, n.must(t, ctx, "three", "list-tree", workspace), "what was in the page cache at the suspend")
	n.end(t, ctx, "three", 30*time.Second)
	requireStale(t, n.restoreWithClaim(ctx, "stale", "second", three))
	c.release(t, three)
}

// A claim another VM of the node writes to is not given to a second, not even while the first is
// paused, and one that holds files of another runtime is refused with nothing of it changed.
func TestE2E_AClaimInUseOrWithOtherFilesIsRefused(t *testing.T) {
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), claimTestBound)
	defer cancel()
	n.arm(t)
	image := n.pullEntryAs(t, "refused", "0:0", nil)
	refused := func(id string, volume *v1alpha2.Volume, why string) {
		t.Helper()
		_, err := n.client.CreateMachine(ctx, claimPod(id, volume))
		require.NoError(t, err)
		_, err = n.client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: id})
		require.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, v1alpha2.KindOf(err), "%v", err)
		assert.Contains(t, err.Error(), why)
	}

	c := newClaim(t, n, "data", 96<<20)
	one, two := c.publish(t, "one"), c.publish(t, "two")
	n.runClaimPod(t, ctx, "one", image.Digest, claimVolume(one, 96<<20))
	refused("two", claimVolume(two, 96<<20), "in use by another VM")
	_, err := n.client.PauseMachine(ctx, &v1alpha2.PauseMachineRequest{MachineId: "one"})
	require.NoError(t, err)
	// The lock is the VM's and not the daemon's.
	n.restartDaemon()
	n.renew(t, time.Hour, 2)
	_, err = n.client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "two"})
	require.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, v1alpha2.KindOf(err), "%v", err)
	assert.Contains(t, err.Error(), "in use by another VM")
	n.end(t, ctx, "one", 0)
	_, err = n.client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "two"})
	require.NoError(t, err, "the control: the claim is free once the VM is gone")

	used := newClaim(t, n, "used", 96<<20)
	require.NoError(t, os.WriteFile(filepath.Join(used.staged, "notes.txt"), []byte("of another runtime"), 0o640))
	refused("used", claimVolume(used.publish(t, "used"), 96<<20), `"notes.txt" among them`)
	assert.ElementsMatch(t, []string{"lost+found", "notes.txt"}, used.entries(t))

	bare := filepath.Join(n.work, "bare")
	require.NoError(t, os.Mkdir(bare, 0o755))
	refused("bare", claimVolume(bare, 96<<20), "nothing is mounted at")
	left, err := os.ReadDir(bare)
	require.NoError(t, err)
	assert.Empty(t, left, "no disk is made on the node's own filesystem")
}

// The node agent killed while it makes a claim's disk leaves no disk that looks whole: the next
// start makes it anew and removes what was left.
func TestE2E_ADiskWhoseMakingWasCutShortIsMadeAnew(t *testing.T) {
	var hold string
	n := startNodeWith(t, func(n *node, config map[string]any) {
		hold = filepath.Join(n.work, "hold")
		require.NoError(t, os.WriteFile(hold, nil, 0o600))
		script := filepath.Join(n.work, "mkfs-held")
		// A claim's disk is formatted through descriptor 3, and nothing else is.
		require.NoError(t, os.WriteFile(script, fmt.Appendf(nil, `#!/bin/sh
case "$*" in */proc/self/fd/3*)
	if [ -e %[1]s ]; then
		printf 'half a disk' >&3
		: >%[1]s.reached
		while [ -e %[1]s ]; do sleep 0.2; done
		exit 1
	fi ;;
esac
exec %[2]s "$@"
`, hold, mkfsExt4()), 0o755))
		config["disk"] = map[string]any{"mkfs": script}
	})
	ctx, cancel := context.WithTimeout(context.Background(), claimTestBound)
	defer cancel()
	n.arm(t)
	image := n.pullEntryAs(t, "cut-short", "0:0", nil)
	c := newClaim(t, n, "data", 96<<20)
	volume := claimVolume(c.publish(t, "one"), 96<<20)
	_, err := n.client.CreateMachine(ctx, claimPod("one", volume))
	require.NoError(t, err)

	started := make(chan error, 1)
	client := n.client
	go func() {
		_, err := client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "one"})
		started <- err
	}()
	require.Eventually(t, func() bool { _, err := os.Stat(hold + ".reached"); return err == nil }, time.Minute, 50*time.Millisecond, "the disk is being formatted")
	require.NoError(t, n.cmd.Process.Kill())
	<-n.exited
	require.Error(t, <-started)
	left, err := filepath.Glob(filepath.Join(c.staged, ".mica-volume.new-*", "disk.img"))
	require.NoError(t, err)
	require.Len(t, left, 1, "the unfinished disk is under its own name: %v", c.entries(t))
	_, err = os.Lstat(filepath.Join(c.staged, ".mica-volume"))
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.NoError(t, os.Remove(hold))

	n.startDaemon()
	n.renew(t, time.Hour, 2)
	n.runClaimPod(t, ctx, "two", image.Digest, volume)
	n.must(t, ctx, "two", "append", workspace+"/file", "written")
	assert.ElementsMatch(t, []string{"lost+found", ".mica-volume"}, c.entries(t))
}

// A claim filled by its container answers it ENOSPC with room left in the claim's own filesystem,
// and the VM and the node go on. The claim is grown while the disk fills it, and the next Pod has
// the new room: what the image itself occupies counts as the image's.
func TestE2E_AFullClaimAnswersENOSPCAndGrowsAtTheNextPod(t *testing.T) {
	const small, large = 96 << 20, 256 << 20
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), claimTestBound)
	defer cancel()
	n.arm(t)
	image := n.pullEntryAs(t, "full", "0:0", nil)
	c := newClaim(t, n, "data", small)

	one := c.publish(t, "one")
	n.runClaimPod(t, ctx, "one", image.Digest, claimVolume(one, small))
	n.must(t, ctx, "one", "append", workspace+"/kept", "written before")
	before := claimBytes(t, n.must(t, ctx, "one", "disk-size", workspace))
	assert.Equal(t, "no space\n", n.must(t, ctx, "one", "fill", workspace+"/filler"))
	var outer syscall.Statfs_t
	require.NoError(t, syscall.Statfs(c.staged, &outer))
	assert.Positive(t, outer.Bavail, "the claim's own filesystem is not full")
	assert.Equal(t, "written before\n", n.must(t, ctx, "one", "cat", workspace+"/kept"))
	n.must(t, ctx, "one", "remove", workspace+"/filler")
	n.must(t, ctx, "one", "append", workspace+"/kept", "and after")
	assert.Equal(t, "no space\n", n.must(t, ctx, "one", "fill", workspace+"/filler"))
	n.end(t, ctx, "one", 30*time.Second)

	c.grow(t, large)
	n.runClaimPod(t, ctx, "two", image.Digest, claimVolume(one, large))
	after := claimBytes(t, n.must(t, ctx, "two", "disk-size", workspace))
	// The disk was filled, so counting its own blocks as taken would leave about 160 MiB.
	assert.Greater(t, after, int64(195<<20), "from %d bytes", before)
	assert.Less(t, after, int64(large))
	assert.Equal(t, "written before\nand after\n", n.must(t, ctx, "two", "cat", workspace+"/kept"))
	n.end(t, ctx, "two", 30*time.Second)
	c.release(t, one)
}

// claimBytes is the size of the filesystem in what "disk-size" printed.
func claimBytes(t *testing.T, line string) int64 {
	t.Helper()
	for field := range strings.FieldsSeq(line) {
		if value, ok := strings.CutPrefix(field, "fs_bytes="); ok {
			size, err := strconv.ParseInt(value, 10, 64)
			require.NoError(t, err)
			return size
		}
	}
	require.Fail(t, "no fs_bytes", line)
	return 0
}

// For a Pod with an fsGroup the kubelet gives every file of the claim's filesystem that group and
// more rights before the Pod starts, the disk's files among them. The VM still opens its disk, and
// so does the next one with another group; the container's top directory has the Pod's group.
func TestE2E_AClaimWorksForPodsWithAnFSGroup(t *testing.T) {
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), claimTestBound)
	defer cancel()
	n.arm(t)
	image := n.pullEntryAs(t, "fsgroup", "1000:1000", nil)
	c := newClaim(t, n, "data", 96<<20)
	for i, group := range []uint32{3000, 4000} {
		pod := "pod-" + strconv.Itoa(i)
		at := c.publish(t, pod)
		applyFSGroup(t, at, int(group))
		volume := claimVolume(at, 96<<20)
		volume.FsGroup = group
		n.runClaimPod(t, ctx, pod, image.Digest, volume)
		assert.Equal(t, fmt.Sprintf("mode=2777 uid=0 gid=%d\n", group), n.must(t, ctx, pod, "stat", workspace))
		n.must(t, ctx, pod, "append", workspace+"/of-"+pod, "written")
		assert.Equal(t, fmt.Sprintf("mode=0644 uid=1000 gid=%d\n", group), n.must(t, ctx, pod, "stat", workspace+"/of-"+pod))
		if i > 0 {
			assert.Equal(t, "mode=0644 uid=1000 gid=3000\n", n.must(t, ctx, pod, "stat", workspace+"/of-pod-0"), "what lies in the claim keeps its group")
		}
		n.end(t, ctx, pod, 30*time.Second)
		hostRun(t, "umount", at)
	}
}

// applyFSGroup changes a claim as the kubelet's SetVolumeOwnership does.
func applyFSGroup(t *testing.T, root string, group int) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return os.Lchown(path, -1, group)
		}
		mode := info.Mode() | 0o660
		if d.IsDir() {
			mode |= fs.ModeSetgid | 0o110
		}
		return errors.Join(os.Lchown(path, -1, group), os.Chmod(path, mode))
	}))
}

// blockRenewal puts a mount of a filesystem of its own where micad writes a
// disk's next record, so that a renewal of the generation fails, or hangs while that filesystem is
// frozen. The renewal comes after a restore's load and before its resume.
func blockRenewal(t *testing.T, n *node, at string) (frozen string, clear func()) {
	t.Helper()
	backed, frozen := filepath.Join(n.work, "blocker.volume"), filepath.Join(n.work, "blocker")
	require.NoError(t, os.MkdirAll(frozen, 0o755))
	hostRun(t, "truncate", "-s", "16M", backed)
	hostRun(t, mkfsExt4(), "-q", "-F", backed)
	hostRun(t, "mount", "-o", "loop", backed, frozen)
	target := filepath.Join(at, ".mica-volume", "disk.json.new")
	require.NoError(t, os.Mkdir(target, 0o700))
	hostRun(t, "mount", "--bind", frozen, target)
	t.Cleanup(func() {
		_ = exec.Command("fsfreeze", "-u", frozen).Run()
		_ = exec.Command("umount", "-l", target, frozen).Run()
	})
	return frozen, func() {
		hostRun(t, "umount", target)
		hostRun(t, "umount", frozen)
		require.NoError(t, os.Remove(target))
	}
}

// stuck says whether a thread of the process waits in the kernel to write to a frozen filesystem.
func stuck(pid int) bool {
	stacks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/stack", pid))
	for _, path := range stacks {
		if raw, err := os.ReadFile(path); err == nil && (strings.Contains(string(raw), "mnt_want_write") || strings.Contains(string(raw), "percpu_rwsem_wait")) {
			return true
		}
	}
	return false
}

// A snapshot stays good through a restore that fails after the VMM has loaded it, and through a
// micad killed between the load and the resume, since the VM ran in neither: a later restore has
// the files. A backup of the claim put back and written by another VM is not the snapshot's disk.
func TestE2E_ASnapshotWithAClaimOutlivesFailedRestoresAndIsNotTakenForABackup(t *testing.T) {
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), claimTestBound)
	defer cancel()
	n.arm(t)
	image := n.pullEntryAs(t, "failures", "0:0", nil)
	c := newClaim(t, n, "data", 96<<20)
	at := c.publish(t, "pod")
	volume := claimVolume(at, 96<<20)
	disk := filepath.Join(at, ".mica-volume")

	n.runClaimPod(t, ctx, "one", image.Digest, volume)
	n.must(t, ctx, "one", "append", workspace+"/notes", "backed up")
	n.end(t, ctx, "one", 30*time.Second)
	backup := filepath.Join(n.work, "backup")
	hostRun(t, "cp", "-a", "--sparse=always", disk, backup)
	n.runClaimPod(t, ctx, "two", image.Digest, volume)
	n.must(t, ctx, "two", "append", workspace+"/notes", "suspended")
	n.suspend(t, ctx, "two", "asleep")

	_, unblock := blockRenewal(t, n, at)
	// Each try is under one identifier, as the node agent's are.
	err := n.restoreWithClaim(ctx, "three", "asleep", at)
	require.Error(t, err, "the generation could not be renewed")
	_, stale := v1alpha2.StaleVolume(err)
	assert.False(t, stale, "%v", err)
	assert.NotContains(t, n.listed(t, ctx), "three")
	assert.Empty(t, n.vmmPIDs(t, "three"), "the VMM that loaded the snapshot is ended")
	unblock()

	frozen, unblock := blockRenewal(t, n, at)
	hostRun(t, "fsfreeze", "-f", frozen)
	restored := make(chan error, 1)
	client := n.client
	go func() {
		_, err := client.RestoreMachine(ctx, &v1alpha2.RestoreMachineRequest{
			MachineId: "three", RequestId: "restore-killed", SnapshotId: "asleep",
			Claims: []*v1alpha2.ClaimPath{{Volume: "work", HostPath: at}},
		})
		restored <- err
	}()
	require.Eventually(t, func() bool { return stuck(n.cmd.Process.Pid) }, 2*time.Minute, 50*time.Millisecond, "the restore waits at the renewal")
	require.NotEmpty(t, n.vmmPIDs(t, "three"), "the VMM has loaded the snapshot")
	loaded := modified(t, filepath.Join(disk, "disk.img"))
	require.NoError(t, n.cmd.Process.Kill())
	hostRun(t, "fsfreeze", "-u", frozen) // The kill takes effect once the call it waits in returns.
	<-n.exited
	require.Error(t, <-restored)
	// A VM that ran would thaw its claim by itself within 10 seconds, a write to the disk.
	time.Sleep(12 * time.Second)
	assert.Equal(t, loaded, modified(t, filepath.Join(disk, "disk.img")), "the VM ran with no micad to renew its generation")
	unblock()
	n.startDaemon()
	n.renew(t, time.Hour, 2)
	assert.NotContains(t, n.listed(t, ctx), "three")
	n.waitVMMGone(t, "three")

	require.NoError(t, n.restoreWithClaim(ctx, "three", "asleep", at), "the snapshot is as good as before both")
	assert.Equal(t, "backed up\nsuspended\n", n.must(t, ctx, "three", "cat", workspace+"/notes"))
	n.suspend(t, ctx, "three", "again")

	require.NoError(t, os.RemoveAll(disk))
	hostRun(t, "cp", "-a", "--sparse=always", backup, disk)
	requireStale(t, n.restoreWithClaim(ctx, "stale", "again", at))
	n.runClaimPod(t, ctx, "four", image.Digest, volume)
	assert.Equal(t, "backed up\n", n.must(t, ctx, "four", "cat", workspace+"/notes"))
	n.end(t, ctx, "four", 30*time.Second)
	requireStale(t, n.restoreWithClaim(ctx, "stale", "again", at))
	// The disk has been started as often as when this snapshot was taken: a count of starts would agree.
	requireStale(t, n.restoreWithClaim(ctx, "stale", "asleep", at))
	c.release(t, at)
}

func modified(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.ModTime()
}

// A Pod with two claims has each at its own path. What it wrote and did not sync is written out by
// the stop the node agent makes of containerd's SIGKILL, what it synced outlives a killed VMM, and a
// frozen claim that nobody thaws is writable again by itself. A disk marked with errors is mounted
// with its files and does not grow until it is repaired.
func TestE2E_ClaimsOutliveAStopAKillAndAnErrorMark(t *testing.T) {
	const small, large = 96 << 20, 192 << 20
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), claimTestBound)
	defer cancel()
	n.arm(t)
	image := n.pullEntryAs(t, "ends", "0:0", nil)
	work, more := newClaim(t, n, "work", small), newClaim(t, n, "more", small)
	workAt, moreAt := work.publish(t, "pod"), more.publish(t, "pod")
	run := func(id string, bytes uint64) {
		t.Helper()
		second := claimVolume(moreAt, small)
		second.Name = "more"
		n.runMachine(t, ctx, claimPod(id, claimVolume(workAt, bytes), second))
		n.startMain(t, ctx, id, image.Digest, &v1alpha2.ContainerMount{Volume: "more", Path: "/more"})
	}

	run("one", small)
	n.must(t, ctx, "one", "append", "/more/of-more", "in the page cache")
	n.must(t, ctx, "one", "make-tree", workspace)
	written := n.must(t, ctx, "one", "list-tree", workspace)
	n.end(t, ctx, "one", 30*time.Second)

	run("two", small)
	assert.Equal(t, written, n.must(t, ctx, "two", "list-tree", workspace), "what was not synced at the stop")
	assert.Equal(t, "in the page cache\n", n.must(t, ctx, "two", "cat", "/more/of-more"))
	assert.Equal(t, "of-more\n", n.must(t, ctx, "two", "ls", "/more"), "each claim at its own path")
	n.must(t, ctx, "two", "append", workspace+"/synced", "....")
	n.must(t, ctx, "two", "put", workspace+"/synced", "kept")
	for _, pid := range n.vmmPIDs(t, "two") {
		number, err := strconv.Atoi(pid)
		require.NoError(t, err)
		require.NoError(t, syscall.Kill(number, syscall.SIGKILL))
	}
	n.waitState(t, ctx, "two", v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	n.end(t, ctx, "two", 0)

	run("three", small)
	assert.Equal(t, "kept\n", n.must(t, ctx, "three", "cat", workspace+"/synced"), "what was synced before the VMM was killed")
	n.freezeClaims(t, ctx, "three")
	begun := time.Now()
	n.must(t, ctx, "three", "append", workspace+"/after", "written after the guest's own thaw")
	waited := time.Since(begun)
	assert.Greater(t, waited, 5*time.Second, "the control: the claim was frozen")
	assert.Less(t, waited, 25*time.Second)
	before := claimBytes(t, n.must(t, ctx, "three", "disk-size", workspace))
	n.end(t, ctx, "three", 30*time.Second)

	disk := filepath.Join(workAt, ".mica-volume", "disk.img")
	hostRun(t, "debugfs", "-w", "-R", "set_super_value state 2", disk)
	work.grow(t, large)
	run("four", large)
	assert.Equal(t, "kept\n", n.must(t, ctx, "four", "cat", workspace+"/synced"), "a disk marked with errors is mounted")
	assert.Equal(t, before, claimBytes(t, n.must(t, ctx, "four", "disk-size", workspace)), "and has its old size")
	n.end(t, ctx, "four", 30*time.Second)
	out, err := exec.Command("e2fsck", "-fy", disk).CombinedOutput()
	if exit := (*exec.ExitError)(nil); err != nil {
		require.ErrorAs(t, err, &exit, "%s", out)
		require.Equal(t, 1, exit.ExitCode(), "1 is repaired: %s", out)
	}
	run("five", large)
	assert.Equal(t, "kept\n", n.must(t, ctx, "five", "cat", workspace+"/synced"))
	assert.Greater(t, claimBytes(t, n.must(t, ctx, "five", "disk-size", workspace)), int64(small), "the repaired disk grows")
	n.end(t, ctx, "five", 30*time.Second)
	work.release(t, workAt)
	more.release(t, moreAt)
}

// freezeClaims asks the Guest Agent of the VM to freeze its claims, as micad does before a pause,
// over the VMM's vsock socket and with nothing to thaw them after.
func (n *node) freezeClaims(t *testing.T, ctx context.Context, machine string) {
	t.Helper()
	const agentPort = 1024
	run := filepath.Join(n.stateDir, "machines", machine, "run")
	// The socket's path is longer than an address holds, so it is named by its open directory.
	dir, err := os.OpenFile(run, unix.O_PATH|unix.O_DIRECTORY, 0)
	require.NoError(t, err)
	defer dir.Close()
	conn, err := grpc.NewClient("passthrough:///guest",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d/vsock.sock", dir.Fd()))
			if err != nil {
				return nil, err
			}
			if _, err := fmt.Fprintf(conn, "CONNECT %d\n", agentPort); err != nil {
				return nil, errors.Join(err, conn.Close())
			}
			for one := make([]byte, 1); one[0] != '\n'; {
				if _, err := conn.Read(one); err != nil {
					return nil, errors.Join(err, conn.Close())
				}
			}
			return conn, nil
		}))
	require.NoError(t, err)
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The guest's protocol is not a module of the tests; the request and the answer have no fields.
	require.NoError(t, conn.Invoke(ctx, "/mica.guest.v1alpha1.GuestService/FreezeClaims", &emptypb.Empty{}, &emptypb.Empty{}))
}
