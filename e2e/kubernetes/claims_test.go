//go:build kubernetes_real

package kubernetes_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tree makes files of several modes, links and a directory with a sticky bit, and syncs none.
const tree = `cd /workspace; umask 022
mkdir -p a/b; echo one >a/one; chmod 640 a/one; echo run >a/b/run; chmod 755 a/b/run
echo shared >shared; chmod 666 shared; ln -s ../one a/b/link; ln -s /nowhere dangling; ln a/one hard
mkdir all; chmod 1777 all; echo mine >private; chmod 600 private`

// listTree prints each entry's kind, mode, owner, size and link, and the contents every user may read.
const listTree = `cd /workspace; find . | sort | while read -r f; do stat -c '%n %F %a %u:%g %h %s' "$f"; if [ -L "$f" ]; then readlink "$f"; fi; done; cat shared a/b/run`

// The node agent and both micads are ended under a running Pod, first killed and then with their own
// Pod. This test is not parallel, so it ends before the others begin.
func TestClaim_ARunningPodOutlivesTheNodeAgentAndMicad(t *testing.T) {
	v := newVolume(t, "restarts")
	startPod(t, "restarts", podSpec(busybox, 1000, v.name))
	sh(t, "restarts", "echo before >/workspace/file")
	boot, n := bootID(t, "restarts"), count(t, "restarts")

	must(t, "pkill", "-KILL", "-x", "micad")
	must(t, "pkill", "-KILL", "-x", "mica-node")
	eventually(t, "the killed programs run again", func() error {
		out, err := run("", "kubectl", "-n", "mica-system", "get", "pods", "-l", "app.kubernetes.io/name=mica-node", "-o", "jsonpath={.items[*].status.containerStatuses[*].restartCount}/{.items[*].status.containerStatuses[*].ready}")
		if err == nil && (strings.Contains(" "+out, " 0") || strings.Contains(out, "false")) {
			err = fmt.Errorf("the restarts and readiness are %s", out)
		}
		return err
	})
	requireMemory(t, "restarts", boot, n)
	sh(t, "restarts", "echo killed >>/workspace/file")

	must(t, "kubectl", "-n", "mica-system", "delete", "pod", "-l", "app.kubernetes.io/name=mica-node", "--timeout=200s")
	must(t, "kubectl", "-n", "mica-system", "rollout", "status", "daemonset/mica-node", "--timeout=200s")
	requireMemory(t, "restarts", boot, n)
	sh(t, "restarts", "echo restarted >>/workspace/file")

	deletePod(t, "restarts")
	v.requireFree(t)
	startPod(t, "restarts", podSpec(busybox, 1000, v.name))
	assert.Equal(t, "before\nkilled\nrestarted\n", sh(t, "restarts", "cat /workspace/file"))
	deletePod(t, "restarts")
}

// The image is changed as a client changes it: Suspended with the new template in one call, and
// Running again once mica-controller has released the memory of the old image.
func TestClaim_TheFilesOutliveAChangeOfImageAndUser(t *testing.T) {
	t.Parallel()
	v := newVolume(t, "image")
	startSandbox(t, "image", podSpec(busybox, 1000, v.name))
	sh(t, "image", tree)
	written, boot := sh(t, "image", listTree), bootID(t, "image")
	require.Contains(t, written, "./a/b/run regular file 755 1000:1000", "the setup")

	suspend(t, "image", podSpec(alpine, 2000, v.name))
	resume(t, "image")
	assert.NotEqual(t, boot, bootID(t, "image"))
	sh(t, "image", "test -f /etc/alpine-release")
	assert.Equal(t, "2000\n", sh(t, "image", "id -u"))
	assert.Equal(t, written, sh(t, "image", listTree))
	sh(t, "image", "echo two >>/workspace/shared; echo new >/workspace/new; mkdir /workspace/dir")
	assert.Equal(t, "2000:2000\n", sh(t, "image", "stat -c %u:%g /workspace/new"))
	assert.Equal(t, "refused\n", sh(t, "image", "cat /workspace/private 2>/dev/null || echo refused"), "a file of the first user stays the first user's")
	must(t, "kubectl", "delete", "sandbox", "image")
}

func TestClaim_ASuspendKeepsTheMemoryAndTheFiles(t *testing.T) {
	t.Parallel()
	v := newVolume(t, "suspend")
	spec := templateSpec(v.name)
	first := startSandbox(t, "suspend", spec)
	sh(t, "suspend", tree)
	written, boot, n := sh(t, "suspend", listTree), bootID(t, "suspend"), count(t, "suspend")

	suspend(t, "suspend", nil)
	v.requireFree(t)
	assert.NotEqual(t, first, resume(t, "suspend"), "it is another Pod")
	requireMemory(t, "suspend", boot, n)
	assert.Equal(t, written, sh(t, "suspend", listTree))
	sh(t, "suspend", "echo after >/workspace/after; sync")

	n = count(t, "suspend")
	suspend(t, "suspend", nil)
	resume(t, "suspend")
	requireMemory(t, "suspend", boot, n)
	assert.Equal(t, "after\n", sh(t, "suspend", "cat /workspace/after"))
	must(t, "kubectl", "delete", "sandbox", "suspend")
}

// templateSpec is podSpec with what makes the API server's Pods of one unchanged template differ:
// the service account's token volume, resolved field references and a request below the limit.
func templateSpec(claim string) object {
	spec := podSpec(busybox, 1000, claim)
	spec["automountServiceAccountToken"] = true
	main := spec["containers"].([]object)[0]
	main["env"] = []object{
		{"name": "POD", "valueFrom": object{"fieldRef": object{"fieldPath": "metadata.name"}}},
		{"name": "UID", "valueFrom": object{"fieldRef": object{"fieldPath": "metadata.uid"}}},
		{"name": "NODE", "valueFrom": object{"fieldRef": object{"fieldPath": "spec.nodeName"}}},
	}
	main["resources"] = object{"requests": object{"cpu": "100m", "memory": "128Mi"}, "limits": object{"cpu": "250m", "memory": "256Mi"}}
	return spec
}

// The sizes are changed as the image is: Suspended with the new template in one call, and Running
// again.
func TestClaim_ASuspendedSandboxStartedWithOtherSizesBootsWithThem(t *testing.T) {
	t.Parallel()
	v := newVolume(t, "size")
	spec := podSpec(busybox, 1000, v.name)
	startSandbox(t, "size", spec)
	sh(t, "size", tree)
	written, boot := sh(t, "size", listTree), bootID(t, "size")
	require.Equal(t, "1\n", sh(t, "size", "nproc"), "the setup")

	larger := podSpec(busybox, 1000, v.name)
	larger["containers"].([]object)[0]["resources"] = object{
		"requests": object{"cpu": "250m", "memory": "256Mi"}, "limits": object{"cpu": "1500m", "memory": "512Mi"},
	}
	suspend(t, "size", larger)
	resume(t, "size")

	assert.NotEqual(t, boot, bootID(t, "size"))
	assert.Equal(t, "2\n", sh(t, "size", "nproc"))
	var kilobytes int
	_, err := fmt.Sscan(sh(t, "size", "awk '/^MemTotal:/{print $2}' /proc/meminfo"), &kilobytes)
	require.NoError(t, err)
	assert.Greater(t, kilobytes, 256*1024)
	assert.LessOrEqual(t, kilobytes, 512*1024)
	assert.Equal(t, written, sh(t, "size", listTree))
	must(t, "kubectl", "delete", "sandbox", "size")
}

// A suspend annotation with no templateDigest, as v0.3.2 wrote it, is one mica-controller leaves
// (ADR 0225 item 7), so the Pod reaches the node, which discards the memory of another size itself.
// With a digest, whether the node or the controller sees the change first is a race.
func TestNoClaim_TheNodeDiscardsTheMemoryOfOtherSizes(t *testing.T) {
	t.Parallel()
	startSandbox(t, "undigested", podSpec(busybox, 1000, ""))
	boot := bootID(t, "undigested")
	suspend(t, "undigested", nil)
	var kept map[string]any
	require.NoError(t, json.Unmarshal([]byte(annotation(t, "undigested", suspendAnnotation)), &kept))
	require.Contains(t, kept, "templateDigest", "the setup")
	delete(kept, "templateDigest")
	undigested, err := json.Marshal(kept)
	require.NoError(t, err)
	must(t, "kubectl", "annotate", "sandbox", "undigested", "--overwrite", suspendAnnotation+"="+string(undigested))

	larger := podSpec(busybox, 1000, "")
	larger["containers"].([]object)[0]["resources"] = object{
		"requests": object{"cpu": "250m", "memory": "256Mi"}, "limits": object{"cpu": "1500m", "memory": "512Mi"},
	}
	patch(t, "undigested", object{"spec": object{"operatingMode": "Running", "podTemplate": object{"spec": larger}}})
	uid := ready(t, "undigested")

	assert.NotEqual(t, boot, bootID(t, "undigested"))
	events := eventsOf(t, uid)
	assert.Contains(t, events, "Warning SuspendSnapshotDiscarded: ")
	assert.Contains(t, events, "container main: cpu 250m, now 1500m")
	assert.Contains(t, events, "container main: memory 256Mi, now 512Mi")
	assert.JSONEq(t, string(undigested), annotation(t, "undigested", suspendAnnotation), "the annotation is its owner's")
	assert.Empty(t, annotation(t, "undigested", releasedAnnotation))
	must(t, "kubectl", "delete", "sandbox", "undigested")
}

func TestClaim_AClaimAnotherPodWroteToBootsColdWithItsFiles(t *testing.T) {
	t.Parallel()
	v := newVolume(t, "stale")
	startSandbox(t, "stale", podSpec(busybox, 1000, v.name))
	sh(t, "stale", "echo first >/workspace/first")
	boot := bootID(t, "stale")
	suspend(t, "stale", nil)

	startPod(t, "stale-other", podSpec(alpine, 2000, v.name))
	assert.Equal(t, "first\n", sh(t, "stale-other", "cat /workspace/first"))
	sh(t, "stale-other", "echo second >/workspace/second")
	deletePod(t, "stale-other")

	uid := resume(t, "stale")
	assert.NotEqual(t, boot, bootID(t, "stale"))
	assert.Equal(t, "first\nsecond\n", sh(t, "stale", "cat /workspace/first /workspace/second"))
	assert.Contains(t, eventsOf(t, uid), "Warning SuspendSnapshotDiscarded: ")
	must(t, "kubectl", "delete", "sandbox", "stale")
}

func TestClaim_ADeletedPodLeavesTheVolumeToTheNext(t *testing.T) {
	t.Parallel()
	v := newVolume(t, "deleted")
	startPod(t, "deleted-1", podSpec(busybox, 1000, v.name))
	sh(t, "deleted-1", "echo kept >/workspace/file")
	deletePod(t, "deleted-1")
	v.requireFree(t)
	assert.Equal(t, []string{v.path + "/.mica-volume"}, v.entries(t))
	startPod(t, "deleted-2", podSpec(busybox, 1000, v.name))
	assert.Equal(t, "kept\n", sh(t, "deleted-2", "cat /workspace/file"))
	deletePod(t, "deleted-2")
	v.requireFree(t)
}

func TestNoClaim_ASandboxWorksAsBefore(t *testing.T) {
	t.Parallel()
	startSandbox(t, "plain", podSpec(busybox, 1000, ""))
	sh(t, "plain", tree)
	written, boot, n := sh(t, "plain", listTree), bootID(t, "plain"), count(t, "plain")

	suspend(t, "plain", nil)
	resume(t, "plain")
	requireMemory(t, "plain", boot, n)
	assert.Equal(t, written, sh(t, "plain", listTree))

	suspend(t, "plain", podSpec(alpine, 2000, ""))
	resume(t, "plain")
	assert.Empty(t, sh(t, "plain", "ls -A /workspace"), "an emptyDir is its Pod's")
	must(t, "kubectl", "delete", "sandbox", "plain")
}

// A restored VM's page server is under no limit of the Pod's: on Linux 6.18 and later a vCPU that
// waits for a page can use up the Pod's CPU limit, and the page server under it would never answer
// (ADR 0226). The loop in the guest keeps the Pod at its limit over the suspends and restores.
func TestNoClaim_ARestoredVMsPageServerIsOutsideThePodsCPULimit(t *testing.T) {
	t.Parallel()
	startSandbox(t, "limited", podSpec(busybox, 1000, ""))
	sh(t, "limited", "(while :; do :; done) >/dev/null 2>&1 &")
	boot := bootID(t, "limited")
	for range 3 {
		n := count(t, "limited")
		suspend(t, "limited", nil)
		resume(t, "limited")
		requireMemory(t, "limited", boot, n)
	}

	servers := 0
	cmdlines, err := filepath.Glob("/proc/[0-9]*/cmdline")
	require.NoError(t, err)
	for _, path := range cmdlines {
		line, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(line), "\x00serve-memory\x00") {
			continue
		}
		cgroup, err := os.ReadFile(filepath.Join(filepath.Dir(path), "cgroup"))
		if err != nil || len(cgroup) == 0 {
			continue // Another test's VM ended.
		}
		servers++
		assert.Regexp(t, `^0::/[^/]+-vmm-pages/[^/]+\n$`, string(cgroup))
	}
	assert.Positive(t, servers, "control: the restored VM has a page server")
	must(t, "kubectl", "delete", "sandbox", "limited")
}
