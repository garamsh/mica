//go:build e2e_real

package e2e_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1beta1 "github.com/garamsh/mica/lib/computerapi/computer/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/computertest"
	driverv1beta1 "github.com/garamsh/mica/lib/computerapi/driver/v1beta1"
	monitorv1beta1 "github.com/garamsh/mica/lib/computerapi/monitor/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/plugin"
)

// monitorPlugin publishes a plugin for a base of the os-release, whose one service is the monitor of
// testdata/entry, and answers its reference.
func monitorPlugin(t *testing.T, n *node, osID, osVersionID string) string {
	t.Helper()
	program, err := entryProgram()
	require.NoError(t, err)
	tree := layer(dir("usr"), dir("usr/bin"), executable("usr/bin/e2e-monitor", string(program)))
	sum := sha256.Sum256(tree)
	id := fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	usr := filepath.Join(t.TempDir(), "usr.erofs")
	// As mica plugin build makes a layer.
	mkfs := exec.Command(os.Getenv(envMkfsErofs), "--quiet", "-T0", "--mkfs-time", "--tar=f", "--aufs", "--ovlfs-strip=1", "-U"+id, usr)
	mkfs.Stdin = bytes.NewReader(tree)
	out, err := mkfs.CombinedOutput()
	require.NoError(t, err, "%s", out)
	image, err := os.ReadFile(usr)
	require.NoError(t, err)
	drivers, err := json.Marshal([]driverv1beta1.Declaration{{
		Kind: computerapi.CapabilityMonitor, Contract: driverv1beta1.ContractVersion, Service: "e2e-monitor", Port: 5003,
		SharedMemory: &driverv1beta1.SlotLayout{Slots: 3, SlotBytes: 2 << 20},
	}})
	require.NoError(t, err)
	config, err := json.Marshal(plugin.Config{
		Name: "e2e-monitor", Version: "1.0.0", Base: plugin.Base{OSID: osID, OSVersionID: osVersionID, Architecture: "amd64"},
		Drivers: drivers, Services: []string{"/usr/bin/e2e-monitor monitor 5003"},
	})
	require.NoError(t, err)
	blob := func(mediaType string, body []byte) descriptor {
		digest, size := n.registry.put(mediaType, body)
		return descriptor{MediaType: mediaType, Digest: digest, Size: size}
	}
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json", "artifactType": plugin.ArtifactType,
		"config": blob(plugin.MediaTypeConfig, config), "layers": []descriptor{blob(plugin.MediaTypeUsrLayer, image)},
	})
	require.NoError(t, err)
	digest, _ := n.registry.put("application/vnd.oci.image.manifest.v1+json", manifest)
	return n.registry.host + "/plugins/e2e-monitor@" + digest
}

// watchesMonitor asks for the computer's monitor in a session of its own, and answers why it was not given.
func watchesMonitor(ctx context.Context, cfg computertest.Config) error {
	at := cfg.Endpoint
	at.Socket = cfg.Agent.Socket
	conn, err := at.Dial(ctx, computerapi.PathControl, nil, wire.MaxControl)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	err = conn.Send(&computerv1beta1.ControlRequest{Id: 1, Request: &computerv1beta1.ControlRequest_Acquire{Acquire: &computerv1beta1.Acquire{
		Capability: computerapi.CapabilityMonitor, Role: computerv1beta1.Role_ROLE_AGENT, Mode: computerv1beta1.Mode_MODE_WATCH,
		Watch: &computerv1beta1.Acquire_Monitor{Monitor: &monitorv1beta1.Watch{Formats: []monitorv1beta1.Format{monitorv1beta1.Format_FORMAT_XRGB8888}}},
	}}})
	for err == nil {
		m := &computerv1beta1.ControlMessage{}
		if _, err = conn.Receive(m); err != nil || m.GetAnswer().GetId() != 1 {
			continue
		}
		if refusal := m.GetAnswer().GetRefusal(); refusal != nil {
			return fmt.Errorf("refused: %s %s", refusal.GetReason(), refusal.GetDetail())
		}
		return nil
	}
	return err
}

// A computer of one host has the devices of the plugins that its Sandbox lists, and a client reads them on
// its socket: the whole frames of a monitor here, which come again after the computer was suspended and
// after its VM ended.
func TestE2E_AComputerOfOneHostHasTheDevicesOfItsPlugins(t *testing.T) {
	var state string
	n := startNodeWith(t, func(n *node, config map[string]any) {
		// A layer is on the file system of micad's own state.
		state = filepath.Join(n.stateDir, "one-host")
		layers := filepath.Join(state, "plugins", "sha256")
		require.NoError(t, os.MkdirAll(layers, 0o755))
		config["layers"] = map[string]any{"directory": layers}
		config["shared_memory"] = map[string]any{"directory": filepath.Join(n.work, "shared-memory"), "max_bytes": 256 << 20}
	})
	// The process's root is the directory its program is alone in.
	alone := filepath.Join(n.work, "device-reader")
	require.NoError(t, os.Mkdir(alone, 0o755))
	reader := copyFile(t, os.Getenv(envDeviceReader), filepath.Join(alone, "mica-device-reader"), 0o755)
	cgroup := "/sys/fs/cgroup/" + filepath.Base(n.work) + "-devices"
	t.Cleanup(func() { killCgroup(cgroup); removeCgroup(cgroup) })
	h := startOneHost(t, n, func(config map[string]any) {
		config["state_dir"] = state
		config["devices"] = map[string]any{"reader": reader, "cgroup": cgroup, "users": map[string]any{"first": 200000, "count": 8}}
	})

	image := n.registry.publish("shell", []string{"/bin/sh"}, hostPrograms(t, "sh", "echo", "cat", "seq", "sleep"),
		layer(dir("etc"), file("etc/os-release", "ID=e2e\nVERSION_ID=1\n"), dir("usr"), dir("usr/bin"), dir("opt")))
	list, err := json.Marshal([]any{map[string]any{"name": "e2e-monitor", "ref": monitorPlugin(t, n, "e2e", "1"), "devices": map[string]any{computerapi.CapabilityMonitor: map[string]any{}}}})
	require.NoError(t, err)
	sandbox := func(mode string) map[string]any {
		return map[string]any{
			"apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox",
			"metadata": map[string]any{"annotations": map[string]any{"sandbox.garam.sh/plugins": string(list)}},
			"spec": map[string]any{"operatingMode": mode, "podTemplate": map[string]any{"spec": map[string]any{
				"runtimeClassName": oneHostRuntime,
				"containers": []any{map[string]any{
					"name": "computer", "image": image.Repository + "@" + image.Digest, "args": []any{"-c", "exec sleep infinity"},
					"resources": map[string]any{"limits": map[string]any{"cpu": "1", "memory": "512Mi"}},
				}},
			}}},
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	code, made := h.call(t, ctx, http.MethodPut, "desk", sandbox("Running"))
	require.Equal(t, http.StatusCreated, code)
	cfg := h.suite(t, "desk")
	shows := func(when string) {
		// A client asks again while a device comes back, as after a wake.
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
			err := watchesMonitor(ctx, cfg)
			if err == nil {
				break
			}
			require.True(t, time.Now().Before(deadline), "the monitor %s: %v", when, err)
		}
		// The other scenarios want a pointer too, or a computer no pool was opened of in the last minute.
		frames := slices.IndexFunc(computertest.Scenarios(computertest.PartSession), func(s computertest.Scenario) bool { return s.Name == "WholeFrames" })
		require.GreaterOrEqual(t, frames, 0)
		t.Run(when, func(t *testing.T) { computertest.Scenarios(computertest.PartSession)[frames].Check(t, cfg) })
	}
	h.waitCondition(t, ctx, "desk", "sandbox.garam.sh/Plugins")
	shows("at the start")

	code, _ = h.call(t, ctx, http.MethodPut, "desk", sandbox("Suspended"))
	require.Equal(t, http.StatusOK, code)
	h.waitCondition(t, ctx, "desk", "Suspended")
	code, _ = h.call(t, ctx, http.MethodPut, "desk", sandbox("Running"))
	require.Equal(t, http.StatusOK, code)
	h.waitCondition(t, ctx, "desk", "Ready")
	shows("after a suspend")

	vm, err := h.machineOf(ctx, made.Metadata.UID)
	require.NoError(t, err)
	vmm := n.vmmPIDs(t, vm)
	require.NotEmpty(t, vmm)
	for _, pid := range vmm {
		number, err := strconv.Atoi(pid)
		require.NoError(t, err)
		require.NoError(t, syscall.Kill(number, syscall.SIGKILL))
	}
	require.Eventually(t, func() bool {
		now := n.vmmPIDs(t, vm)
		return len(now) > 0 && !slices.Equal(now, vmm)
	}, time.Minute, 100*time.Millisecond, "the VM is not started again")
	shows("after the VM's end")
	h.remove(t, "desk")
	require.Empty(t, h.vms(t, ctx))
}
