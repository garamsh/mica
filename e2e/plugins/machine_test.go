//go:build plugins_real

package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/runtimeapi"
	"github.com/garamsh/mica/lib/runtimeapi/handover"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// ready is how long a service may take from the plugin's start to its first answer.
const ready = time.Minute

func input(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	require.NotEmpty(t, value, "%s is not set: the target of the Makefile that runs this test says what it is", name)
	return value
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
}

// built is one plugin of an image layout.
type built struct {
	layout string
	config plugin.Config
	layers []descriptor
}

func (b built) blob(digest string) string {
	return filepath.Join(b.layout, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
}

func readJSON(t *testing.T, path string, to any) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, to), path)
}

func plugins(t *testing.T, layout string) []built {
	t.Helper()
	var index struct {
		Manifests []descriptor `json:"manifests"`
	}
	readJSON(t, filepath.Join(layout, "index.json"), &index)
	var all []built
	for _, m := range index.Manifests {
		b := built{layout: layout}
		var manifest struct {
			Config descriptor   `json:"config"`
			Layers []descriptor `json:"layers"`
		}
		readJSON(t, b.blob(m.Digest), &manifest)
		readJSON(t, b.blob(manifest.Config.Digest), &b.config)
		b.layers = manifest.Layers
		all = append(all, b)
	}
	require.NotEmpty(t, all, "the layout holds no plugin")
	return all
}

// machine is a running VM.
type machine struct {
	t      *testing.T
	id     string
	socket string
	client v1alpha2.RuntimeServiceClient
	execs  int
	opened []net.Conn
	// wanted is the list of plugins the guest was given.
	wanted []*v1alpha2.Plugin
}

var restarts = map[plugin.RestartPolicy]v1alpha2.RestartPolicy{
	plugin.RestartNo:        v1alpha2.RestartPolicy_RESTART_POLICY_NO,
	plugin.RestartOnFailure: v1alpha2.RestartPolicy_RESTART_POLICY_ON_FAILURE,
	plugin.RestartAlways:    v1alpha2.RestartPolicy_RESTART_POLICY_ALWAYS,
}

// start starts a VM of the image, which reaches nothing (reachInternet).
func start(t *testing.T, image string) *machine {
	t.Helper()
	m := &machine{t: t, socket: input(t, "MICAD_SOCKET"), id: "plugin-" + strconv.FormatInt(time.Now().UnixNano(), 36)}
	conn, err := runtimeapi.Dial(t.Context(), m.socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	m.client = v1alpha2.NewRuntimeServiceClient(conn)
	repository, digest, ok := strings.Cut(image, "@")
	require.True(t, ok, "%s names no digest", image)
	_, err = m.client.PullImage(t.Context(), &v1alpha2.PullImageRequest{Image: &v1alpha2.ImageRef{Repository: repository, Digest: digest}})
	require.NoError(t, err)
	_, err = m.client.CreateMachine(t.Context(), &v1alpha2.CreateMachineRequest{
		MachineId: m.id, RequestId: m.id, ImageDigest: digest,
		Resources:     &v1alpha2.Resources{CpuCount: 2, MemoryBytes: 1 << 30},
		RootDiskBytes: 2 << 30,
		Command:       []string{"/bin/sh", "-c", "exec sleep infinity"},
		// An image's PATH may lack the directory that a plugin's programs are in.
		Env: []*v1alpha2.EnvVar{{Name: "PATH", Value: "/usr/sbin:/usr/bin:/sbin:/bin"}},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, err := m.client.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: m.id, GracePeriod: durationpb.New(time.Second)})
		assert.NoError(t, err)
		_, err = m.client.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: m.id})
		assert.NoError(t, err)
	})
	_, err = m.client.StartMachine(t.Context(), &v1alpha2.StartMachineRequest{MachineId: m.id})
	require.NoError(t, err)
	// A Pod's VM has these names from the Guest Agent, and this one, which is no Pod's, has none. x11vnc
	// and a driver whose screen is gone look for localhost, and would wait for a resolver that this VM
	// does not reach: 5 seconds each time.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := m.run(`printf '127.0.0.1\tlocalhost\n::1\tlocalhost\n' >/etc/hosts`)
		assert.NoError(c, err)
	}, ready, 200*time.Millisecond)
	return m
}

// reachInternet gives the VM to the egress gateway that plugins/release.sh node-start runs beside the
// micad, as mica plugin build gives it a builder VM, and takes it back at the test's end.
func (m *machine) reachInternet() {
	m.t.Helper()
	info, err := m.client.GetRuntimeInfo(m.t.Context(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(m.t, err)
	got, err := m.client.InspectMachine(m.t.Context(), &v1alpha2.InspectMachineRequest{MachineId: m.id})
	require.NoError(m.t, err)
	// The address is release.sh's, and the chart's default.
	table := egressapi.Table{Listen: netip.MustParseAddr("10.77.255.1"), Forbidden: []netip.Prefix{}, Workspaces: []egressapi.Workspace{}}
	for _, p := range info.GetMachinePrefixes() {
		table.WorkspacePrefixes = append(table.WorkspacePrefixes, netip.MustParsePrefix(p))
	}
	empty := table
	for _, a := range got.GetMachine().GetAddresses() {
		if source := netip.MustParseAddr(a); source.Is4() {
			table.Workspaces = []egressapi.Workspace{{ID: m.id, Source: source, Hosts: []string{}, Internet: true}}
		}
	}
	gateway := egressapi.NewClient(input(m.t, "EGRESS_CONTROL"))
	require.NoError(m.t, gateway.SetTable(m.t.Context(), table))
	m.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		assert.NoError(m.t, gateway.SetTable(ctx, empty))
	})
}

// turnOn adds the plugin to the guest's list, as the node agent does.
func (m *machine) turnOn(b built) {
	m.t.Helper()
	p := &v1alpha2.Plugin{
		Name: b.config.Name,
		Base: &v1alpha2.PluginBase{OsId: b.config.Base.OSID, OsVersionId: b.config.Base.OSVersionID, Architecture: b.config.Base.Architecture},
	}
	for _, l := range b.layers {
		data, err := os.ReadFile(b.blob(l.Digest))
		require.NoError(m.t, err)
		require.NoError(m.t, os.WriteFile(filepath.Join(input(m.t, "MICAD_LAYERS"), strings.TrimPrefix(l.Digest, "sha256:")), data, 0o444))
		_, err = m.client.AttachLayer(m.t.Context(), &v1alpha2.AttachLayerRequest{MachineId: m.id, Digest: l.Digest})
		require.NoError(m.t, err)
		if l.MediaType == plugin.MediaTypeEtcLayer {
			p.EtcLayer = l.Digest
		} else {
			p.UsrLayer = l.Digest
		}
	}
	services, unknown := b.config.GuestServices()
	require.Empty(m.t, unknown)
	for _, s := range services {
		p.Services = append(p.Services, &v1alpha2.PluginService{Name: s.Name, Argv: s.Argv, Restart: restarts[s.Restart]})
	}
	m.wanted = append(m.wanted, p)
}

// services gives the guest its list, which starts what does not run yet, and answers how each service is.
func (m *machine) services() map[string]*v1alpha2.PluginServiceExec {
	m.t.Helper()
	applied, err := m.client.ApplyPlugins(m.t.Context(), &v1alpha2.ApplyPluginsRequest{MachineId: m.id, Plugins: m.wanted})
	require.NoError(m.t, err)
	all := map[string]*v1alpha2.PluginServiceExec{}
	for _, s := range applied.GetServices() {
		all[s.GetService()] = s
	}
	return all
}

// write writes a file of the VM.
func (m *machine) write(path string, data []byte) {
	m.t.Helper()
	stream, err := m.client.WriteFile(m.t.Context())
	require.NoError(m.t, err)
	require.NoError(m.t, stream.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Start{Start: &v1alpha2.WriteFileStart{MachineId: m.id, Path: path}}}))
	for chunk := range slices.Chunk(data, 64<<10) {
		require.NoError(m.t, stream.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Chunk{Chunk: chunk}}))
	}
	_, err = stream.CloseAndRecv()
	require.NoError(m.t, err)
}

// program is a shell script that runs in the VM.
type program struct {
	stream v1alpha2.RuntimeService_ReadExecOutputClient
	out    bytes.Buffer
}

func (m *machine) begin(script string) (*program, error) {
	m.execs++
	id := fmt.Sprintf("%s-%d", m.id, m.execs)
	if _, err := m.client.Exec(m.t.Context(), &v1alpha2.ExecRequest{
		ExecId: id, RequestId: id, MachineId: m.id, Command: []string{"/bin/bash", "-c", script}, TimeoutSeconds: 600,
	}); err != nil {
		return nil, err
	}
	stream, err := m.client.ReadExecOutput(m.t.Context(), &v1alpha2.ReadExecOutputRequest{MachineId: m.id, ExecId: id})
	return &program{stream: stream}, err
}

// more waits for more of what it writes, and answers false when it has ended.
func (p *program) more() (bool, error) {
	part, err := p.stream.Recv()
	if err != nil {
		return false, errors.Join(err, errors.New("the output ended before the command"))
	}
	if c := part.GetChunk(); c != nil {
		p.out.Write(c.GetData())
		return true, nil
	}
	if r := part.GetRecord(); r.GetStatus() != v1alpha2.ExecStatus_EXEC_STATUS_EXITED || r.GetExitCode() != 0 {
		return false, fmt.Errorf("the command ended %s with %d: %s", r.GetStatus(), r.GetExitCode(), p.out.String())
	}
	return false, nil
}

// end waits until it has ended, and answers all it wrote.
func (p *program) end() (string, error) {
	for {
		if more, err := p.more(); !more {
			return p.out.String(), err
		}
	}
}

// wrote waits until it has written the text.
func (p *program) wrote(t *testing.T, text string) {
	t.Helper()
	for !strings.Contains(p.out.String(), text) {
		more, err := p.more()
		require.NoError(t, err)
		require.True(t, more, "it wrote %q and not %q", p.out.String(), text)
	}
}

// load is what some processes of a VM take: how many they are, their memory in KiB, each with its share of
// what they have in common, and their processor time so far. root is how many of them root runs.
type load struct {
	processes, root, kib int
	busy                 time.Duration
}

// running answers the load of the processes whose command line is one of the patterns of a shell's case.
func (m *machine) running(patterns string) load {
	m.t.Helper()
	out, err := m.run(fmt.Sprintf(`processes=0 root=0 kib=0 ticks=0
for p in /proc/[0-9]*; do
  [ $p != /proc/$$ ] || continue
  case $(tr '\0' ' ' 2>/dev/null <$p/cmdline) in %s) ;; *) continue ;; esac
  pss=$(sed -n 's/^Pss: *\([0-9]*\) kB/\1/p' $p/smaps_rollup 2>/dev/null)
  read -r _ _ _ _ _ _ _ _ _ _ _ _ _ user system _ 2>/dev/null <$p/stat || continue
  [ "$(stat -c %%u $p 2>/dev/null)" != 0 ] || root=$((root + 1))
  processes=$((processes + 1)) kib=$((kib + ${pss:-0})) ticks=$((ticks + user + system))
done
echo $processes $root $kib $ticks`, patterns))
	require.NoError(m.t, err)
	var l load
	var ticks int
	_, err = fmt.Sscan(out, &l.processes, &l.root, &l.kib, &ticks)
	require.NoError(m.t, err, "%q", out)
	l.busy = time.Duration(ticks) * 10 * time.Millisecond
	return l
}

// spread says how long something took each time.
func spread(all []time.Duration) string {
	slices.Sort(all)
	at := func(percent int) float64 { return float64(all[(len(all)-1)*percent/100].Microseconds()) / 1000 }
	return fmt.Sprintf("p50 %.1f ms, p99 %.1f ms, max %.1f ms of %d", at(50), at(99), at(100), len(all))
}

// run runs a shell script in the VM and answers what it wrote.
func (m *machine) run(script string) (string, error) {
	p, err := m.begin(script)
	if err != nil {
		return "", err
	}
	return p.end()
}

// connect opens a connection to a driver's port, as the driver's host does.
func (m *machine) connect(port uint32) (*wire.Conn, net.Conn, error) {
	answer, err := m.client.ConnectGuestPort(m.t.Context(), &v1alpha2.ConnectGuestPortRequest{MachineId: m.id, Port: port})
	if err != nil {
		return nil, nil, err
	}
	file, err := handover.Receive(m.t.Context(), handover.Socket(m.socket), answer.GetTicket())
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	raw, err := net.FileConn(file)
	if err != nil {
		return nil, nil, err
	}
	m.t.Cleanup(func() { _ = raw.Close() })
	m.opened = append(m.opened, raw)
	return wire.NewConn(raw, wire.MaxDriver), raw, raw.SetDeadline(time.Now().Add(ready))
}

// hangUp closes every connection to the drivers, as a host that ends does.
func (m *machine) hangUp() {
	for _, raw := range m.opened {
		_ = raw.Close()
	}
	m.opened = nil
}

// listens waits until the driver takes connections.
func (m *machine) listens(d driverv1alpha1.Declaration) {
	m.t.Helper()
	require.EventuallyWithT(m.t, func(c *assert.CollectT) {
		_, raw, err := m.connect(d.Port)
		if assert.NoError(c, err, d.Kind) {
			_ = raw.Close()
		}
	}, ready, 200*time.Millisecond)
}

// device is an open device: its two connections, and what it says it is.
type device struct {
	actions, stop *wire.Conn
	ready         *driverv1alpha1.Ready
}

// open opens the device, and has its driver hear from its host until the actions connection ends.
func (m *machine) open(d driverv1alpha1.Declaration) device {
	t := m.t
	t.Helper()
	pair := uint64(time.Now().UnixNano())
	channel := func(which driverv1alpha1.Channel) *wire.Conn {
		conn, _, err := m.connect(d.Port)
		require.NoError(t, err)
		require.NoError(t, conn.Send(&driverv1alpha1.Preamble{Kind: d.Kind, Channel: which, Pair: pair}))
		return conn
	}
	actions, stop := channel(driverv1alpha1.Channel_CHANNEL_ACTIONS), channel(driverv1alpha1.Channel_CHANNEL_STOP)
	open := &driverv1alpha1.Open{Settings: "{}", Epoch: 1}
	if d.SharedMemory != nil {
		// A file of the guest's stands in for the memory the host will give, open to whom that is.
		const path = "/tmp/frames"
		_, err := m.run(fmt.Sprintf("truncate -s %d %[2]s && chgrp 61101 %[2]s && chmod 0660 %[2]s", (uint64(d.SharedMemory.Slots)*d.SharedMemory.SlotBytes+2<<20)>>21<<21, path))
		require.NoError(t, err)
		open.Memory = &driverv1alpha1.SharedMemory{Pool: 1, Path: path, Slots: d.SharedMemory.Slots, SlotBytes: d.SharedMemory.SlotBytes}
	}
	require.NoError(t, actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Open{Open: open}}))
	said := &driverv1alpha1.DriverMessage{}
	_, err := actions.Receive(said)
	require.NoError(t, err)
	require.NotNil(t, said.GetReady(), "%s: %v", d.Kind, said)
	// A driver lets go of what is held once its host is silent.
	go func() {
		for actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_KeepAlive{KeepAlive: &driverv1alpha1.KeepAlive{}}}) == nil {
			time.Sleep(200 * time.Millisecond)
		}
	}()
	return device{actions, stop, said.GetReady()}
}
