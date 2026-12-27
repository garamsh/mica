//go:build e2e_real

package e2e_test

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// A VM saved by a release that booted an earlier VMM is restored by this one, in the VMM that saved
// it, and stays restorable while it runs there; a Machine booted now runs in this release's VMM
// (ADR 0234). The earlier release is this tree's micad built to hold the earlier version, over that
// version's upstream binary, on the same state directory. Going back is refused: the earlier release
// restores nothing this one's VMM saved, and keeps it for this one to restore.
//
// The controls are the two refusals: this release without the earlier binary refuses the same
// snapshot it then restores with it.
func TestE2E_AVMSavedUnderAnEarlierVMMIsRestoredAfterTheUpgrade(t *testing.T) {
	previous := os.Getenv(envPreviousVersion)
	// The Driver's section as this release has it, and as the earlier one had it.
	var binary, digest, earlierBinary, earlierDigest string
	n := startNodeWith(t, func(n *node, config map[string]any) {
		section := config[driver.section].(map[string]any)
		binary, digest = section["binary"].(string), section["binary_sha256"].(string)
		n.micad = os.Getenv(envPreviousMicad)
		earlierBinary = copyFile(t, os.Getenv(envPreviousVMM), filepath.Join(n.work, "inputs", "previous-vmm"), 0o755)
		earlierDigest = os.Getenv(envPreviousVMMSHA)
		section["binary"], section["binary_sha256"] = earlierBinary, earlierDigest
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	require.Equal(t, previous, n.driverInfo(t, ctx).GetVersion(), "the node starts as the earlier release")
	n.arm(t)
	pulled := n.pullBootable(t, "vmm-version")

	n.runMachine(t, ctx, createRequest("origin", pulled.Digest))
	// A restored guest runs on in the kernel it was saved in; a booted one has another boot ID.
	saved := n.guestBootID(t, ctx, "origin", "origin")
	n.saveAway(t, ctx, "origin", "saved-earlier")

	// The upgrade, first without the earlier binary.
	n.micad = os.Getenv(envMicad)
	n.restartAs(t, map[string]any{"binary": binary, "binary_sha256": digest})
	current := n.driverInfo(t, ctx).GetVersion()
	require.NotEqual(t, previous, current)
	n.arm(t)
	n.refuseRestore(t, ctx, "saved-earlier", "without-the-binary", "this node has "+driver.driver+" "+current+" on ")

	// The upgrade as a package brings it: its vmm.json names each version by the upstream tag, and
	// mica gen micad-config writes the node's configuration from it.
	upgrade := func() {
		t.Helper()
		n.restartFromPackage(t,
			map[string]any{"version": "v" + current, "path": binary, "sha256": digest},
			map[string]any{"version": "v" + previous, "path": earlierBinary, "sha256": earlierDigest})
	}
	upgrade()
	assert.Equal(t, []string{previous}, n.driverInfo(t, ctx).GetRestores())
	n.arm(t)
	woken := n.restore(t, ctx, "saved-earlier", "woken")
	assert.Equal(t, previous, woken.GetVmmVersion(), "the restored Machine runs in the VMM that saved it")
	assert.Equal(t, saved, n.guestBootID(t, ctx, "woken", "woken"), "the guest runs on, not booted again")

	// The daemon reattaches to it, and saves and restores it again in the same VMM.
	n.restartDaemon()
	n.arm(t)
	n.saveAway(t, ctx, "woken", "saved-again")
	again := n.restore(t, ctx, "saved-again", "again")
	assert.Equal(t, previous, again.GetVmmVersion())
	assert.Equal(t, saved, n.guestBootID(t, ctx, "again", "again"))
	n.discard(t, ctx, "again")

	n.runMachine(t, ctx, createRequest("fresh", pulled.Digest))
	got, err := n.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: "fresh"})
	require.NoError(t, err)
	assert.Equal(t, current, got.GetMachine().GetVmmVersion(), "a boot runs this release's VMM")
	booted := n.guestBootID(t, ctx, "fresh", "fresh")
	n.saveAway(t, ctx, "fresh", "saved-now")

	// Going back.
	n.micad = os.Getenv(envPreviousMicad)
	n.restartAs(t, map[string]any{"binary": earlierBinary, "binary_sha256": earlierDigest})
	n.arm(t)
	n.refuseRestore(t, ctx, "saved-now", "gone-back", "this node has "+driver.driver+" "+previous+" on ")

	// The refusal kept the snapshot.
	n.micad = os.Getenv(envMicad)
	upgrade()
	n.arm(t)
	forward := n.restore(t, ctx, "saved-now", "forward")
	assert.Equal(t, current, forward.GetVmmVersion())
	assert.Equal(t, booted, n.guestBootID(t, ctx, "forward", "forward"))
	n.discard(t, ctx, "forward")
}

// restartAs ends the daemon and starts n.micad with the members of the Driver's section replaced by
// those of vmm, and restores only what vmm names.
func (n *node) restartAs(t *testing.T, vmm map[string]any) {
	t.Helper()
	n.stopDaemon()
	raw, err := os.ReadFile(n.configFile)
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, json.Unmarshal(raw, &config))
	section := config[driver.section].(map[string]any)
	delete(section, "restores")
	maps.Copy(section, vmm)
	raw, err = json.Marshal(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(n.configFile, raw, 0o600))
	n.startDaemon()
}

// restartFromPackage ends the daemon and starts n.micad on the configuration mica gen micad-config
// writes from the node's, as its template, and a VMM package's vmm.json that names booted and
// restores earlier.
func (n *node) restartFromPackage(t *testing.T, booted, earlier map[string]any) {
	t.Helper()
	n.stopDaemon()
	raw, err := os.ReadFile(n.configFile)
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, json.Unmarshal(raw, &config))
	section := config[driver.section].(map[string]any)
	delete(section, "restores")
	section["binary"], section["binary_sha256"] = booted["path"], booted["sha256"]

	dir := t.TempDir()
	write := func(name string, v any) string {
		t.Helper()
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		return path
	}
	manifest := maps.Clone(booted)
	manifest["restores"] = []any{earlier}
	write(filepath.Join("vmm", driver.section, "vmm.json"), manifest)
	out, err := exec.Command(os.Getenv(envMica), "gen", "micad-config",
		"--template", write("micad.json.tmpl", config), "--guest", write("guest.json", map[string]any{}),
		"--vmm-dir", filepath.Join(dir, "vmm"), "--out", n.configFile).CombinedOutput()
	require.NoError(t, err, "%s", out)
	n.startDaemon()
}

func (n *node) driverInfo(t *testing.T, ctx context.Context) *v1alpha2.Driver {
	t.Helper()
	info, err := n.client.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	require.Len(t, info.GetDrivers(), 1)
	return info.GetDrivers()[0].GetDriver()
}

func (n *node) guestBootID(t *testing.T, ctx context.Context, machine, id string) string {
	t.Helper()
	out, code := n.exec(t, ctx, machine, id+"-boot-id", "/bin/entry", "head", "/proc/sys/kernel/random/boot_id", "36")
	require.Equal(t, int32(0), code, out)
	require.Len(t, out, 36)
	return out
}

// saveAway snapshots the paused Machine and removes it, as a suspend does.
func (n *node) saveAway(t *testing.T, ctx context.Context, machine, snapshot string) {
	t.Helper()
	_, err := n.client.PauseMachine(ctx, &v1alpha2.PauseMachineRequest{MachineId: machine})
	require.NoError(t, err)
	_, err = n.client.SnapshotMachine(ctx, &v1alpha2.SnapshotMachineRequest{SnapshotId: snapshot, RequestId: "snapshot-" + snapshot, MachineId: machine})
	require.NoError(t, err)
	n.discard(t, ctx, machine)
}

func (n *node) discard(t *testing.T, ctx context.Context, machine string) {
	t.Helper()
	_, err := n.client.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: machine, GracePeriod: durationpb.New(10 * time.Second)})
	require.NoError(t, err)
	_, err = n.client.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: machine})
	require.NoError(t, err)
}

func (n *node) restore(t *testing.T, ctx context.Context, snapshot, machine string) *v1alpha2.Machine {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	restored, err := n.client.RestoreMachine(ctx, &v1alpha2.RestoreMachineRequest{MachineId: machine, RequestId: "restore-" + machine, SnapshotId: snapshot})
	require.NoError(t, err, "%s", n.log())
	require.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, restored.GetMachine().GetState())
	return restored.GetMachine()
}

func (n *node) refuseRestore(t *testing.T, ctx context.Context, snapshot, machine, message string) {
	t.Helper()
	_, err := n.client.RestoreMachine(ctx, &v1alpha2.RestoreMachineRequest{MachineId: machine, RequestId: "restore-" + machine, SnapshotId: snapshot})
	require.Error(t, err)
	assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, v1alpha2.KindOf(err))
	assert.Contains(t, err.Error(), message)
	assert.NotContains(t, n.listed(t, ctx), machine, "the refused restore created no Machine")
}
