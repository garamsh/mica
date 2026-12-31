//go:build e2e_real

package e2e_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// One, four and eight computers start at once from the snapshot of a Pod's VM, which goes on. A program in
// a container finds in each, as in the first, a hostname, a machine ID, an address and random numbers that no
// other has, in the files of its /etc too, though the container ran before the snapshot. One restored as the
// same computer, as a wake does it, is the control: it has the first one's name and machine ID. The log has
// the memory of each count.
func TestE2E_ManyComputersStartFromOneSnapshotAndShareNoIdentity(t *testing.T) {
	const kept = "0123456789abcdef0123456789abcdef"
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	n.arm(t)
	pulled := n.pullBootable(t, "copied", layer(dir("etc"), file("etc/machine-id", kept+"\n")))
	req := createRequest("first", "")
	req.Pod = &v1alpha2.PodForm{}
	n.runMachine(t, ctx, req)
	_, err := n.client.CreateContainer(ctx, &v1alpha2.CreateContainerRequest{
		MachineId: "first", RequestId: "create-main", Name: "main", KubernetesName: "main", ImageDigest: pulled.Digest, Command: []string{"/bin/entry"},
	})
	require.NoError(t, err)
	_, err = n.client.StartContainer(ctx, &v1alpha2.StartContainerRequest{MachineId: "first", Name: "main"})
	require.NoError(t, err)

	_, err = n.client.PauseMachine(ctx, &v1alpha2.PauseMachineRequest{MachineId: "first"})
	require.NoError(t, err)
	_, err = n.client.SnapshotMachine(ctx, &v1alpha2.SnapshotMachineRequest{SnapshotId: "snap", RequestId: "snapshot-snap", MachineId: "first"})
	require.NoError(t, err)
	_, err = n.client.ResumeMachine(ctx, &v1alpha2.ResumeMachineRequest{MachineId: "first"})
	require.NoError(t, err)
	first := n.identityOf(t, ctx, "first")
	require.Equal(t, kept, first.machineID)

	restore := func(id, hostname string) error {
		_, err := n.client.RestoreMachine(ctx, &v1alpha2.RestoreMachineRequest{MachineId: id, RequestId: "restore-" + id, SnapshotId: "snap", Hostname: hostname})
		return err
	}
	require.NoError(t, restore("woken", ""))
	woken := n.identityOf(t, ctx, "woken")
	assert.Equal(t, []string{first.hostname, first.machineID}, []string{woken.hostname, woken.machineID}, "the same computer keeps what it is called")
	assert.NotEqual(t, first.address, woken.address)
	assert.NotEqual(t, first.random, woken.random)
	n.end(t, ctx, "woken", 0)

	for _, count := range []int{1, 4, 8} {
		failed := make([]error, count)
		var restores sync.WaitGroup
		name := func(i int) string { return fmt.Sprintf("copy-%d-of-%d", i+1, count) }
		for i := range count {
			restores.Go(func() { failed[i] = restore(name(i), name(i)) })
		}
		restores.Wait()
		all := []identity{first}
		for i := range count {
			require.NoError(t, failed[i], name(i))
			one := n.identityOf(t, ctx, name(i))
			assert.Equal(t, name(i), one.hostname)
			assert.Regexp(t, regexp.MustCompile(`^[0-9a-f]{32}$`), one.machineID)
			for _, other := range all {
				assert.NotEqual(t, other.machineID, one.machineID, name(i))
				assert.NotEqual(t, other.address, one.address, name(i))
				assert.NotEqual(t, other.random, one.random, name(i))
			}
			all = append(all, one)
		}
		memory := 0
		for i := range count {
			memory += n.memoryOf(t, name(i))
		}
		t.Logf("%d copies at once of a VM of %d MiB: %d MiB of memory, %d MiB each", count, req.Resources.MemoryBytes>>20, memory>>10, memory>>10/count)
		for i := range count {
			n.end(t, ctx, name(i), 0)
		}
	}
}

// identity is what a program in the container main of a VM finds that says which computer it is on.
type identity struct{ hostname, machineID, address, random string }

func (n *node) identityOf(t *testing.T, ctx context.Context, machine string) identity {
	t.Helper()
	entry := func(command ...string) string {
		t.Helper()
		return strings.TrimSpace(n.must(t, ctx, machine, command...))
	}
	inspected, err := n.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: machine})
	require.NoError(t, err)
	require.Len(t, inspected.GetMachine().GetAddresses(), 1, "the node serves IPv4 only")
	address := inspected.GetMachine().GetAddresses()[0]
	found := identity{
		hostname:  entry("cat", "/proc/sys/kernel/hostname"),
		machineID: entry("cat", "/etc/machine-id"), address: address, random: entry("random"),
	}
	assert.Equal(t, found.hostname, entry("cat", "/etc/hostname"), "%s's /etc/hostname", machine)
	assert.Equal(t, "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n"+address+"\t"+found.hostname, entry("cat", "/etc/hosts"), "%s's /etc/hosts", machine)
	return found
}

// memoryOf answers the KiB of memory the processes of a Machine use, its VMM and what gives it its
// snapshot's pages, each with its share of what several of them have.
func (n *node) memoryOf(t *testing.T, machine string) int {
	t.Helper()
	cgroups, err := filepath.Glob("/sys/fs/cgroup/" + filepath.Base(n.work) + "*/" + machine)
	require.NoError(t, err)
	kib := 0
	for _, cgroup := range cgroups {
		for _, pid := range cgroupProcs(cgroup) {
			raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
			require.NoError(t, err)
			_, pss, found := strings.Cut(string(raw), "\nPss:")
			require.True(t, found, "%s", raw)
			one, err := strconv.Atoi(strings.Fields(pss)[0])
			require.NoError(t, err)
			kib += one
		}
	}
	require.NotZero(t, kib, "the processes of %s", machine)
	return kib
}
