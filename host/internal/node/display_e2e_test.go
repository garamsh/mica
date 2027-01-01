//go:build e2e_real && plugins_real

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/host/internal/devices/confine"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/trust"
)

// layouts serve the plugins of the OCI image layouts in directories, as a registry would, unsigned.
type layouts []string

// path answers where the blob is, or where it would be in the first of them.
func (l layouts) path(d trust.Digest) string {
	blob := filepath.Join("blobs", "sha256", strings.TrimPrefix(d.String(), "sha256:"))
	for _, dir := range l {
		if _, err := os.Stat(filepath.Join(dir, blob)); err == nil {
			return filepath.Join(dir, blob)
		}
	}
	return filepath.Join(l[0], blob)
}

func (l layouts) Manifest(_ context.Context, _ string, d trust.Digest) ([]byte, error) {
	return os.ReadFile(l.path(d))
}

func (l layouts) Blob(_ context.Context, _ string, b PluginBlob) (io.ReadCloser, error) {
	return os.Open(l.path(b.Digest))
}

func (l layouts) Signatures(context.Context, string, trust.Digest) ([]trust.Signature, error) {
	return nil, nil
}

// plugin answers the digest of the plugin that the layout in dir has for the image, or its first where the
// image is empty, and what it was built on.
func (l layouts) plugin(t *testing.T, dir, image string) (digest string, base plugin.Base) {
	t.Helper()
	type descriptor struct {
		Digest string `json:"digest"`
	}
	read := func(path string, to any) {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, to), path)
	}
	at := func(d descriptor) string {
		parsed, err := trust.ParseDigest(d.Digest)
		require.NoError(t, err)
		return l.path(parsed)
	}
	var index struct {
		Manifests []descriptor `json:"manifests"`
	}
	read(filepath.Join(dir, "index.json"), &index)
	for _, d := range index.Manifests {
		var manifest struct {
			Config descriptor `json:"config"`
		}
		read(at(d), &manifest)
		var config plugin.Config
		read(at(manifest.Config), &config)
		if image == "" || config.Base.Image == image {
			return d.Digest, config.Base
		}
	}
	require.Fail(t, "a layout holds no plugin for the image", "%s, %q", dir, image)
	return "", plugin.Base{}
}

// realDesks makes computers whose devices the drivers of plugins drive, those of a screen among them,
// each a Pod with a VM of its own on a micad that runs.
type realDesks struct {
	socket, layers string
	// plugins are the names of the plugins, and layouts where each is.
	plugins []string
	layouts layouts
	starter *confine.Starter
}

func input(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	require.NotEmpty(t, value, "%s is not set: the Makefile's target of this test says what it is", name)
	return value
}

func newRealDesks(t *testing.T, plugins ...string) *realDesks {
	t.Helper()
	d := &realDesks{socket: input(t, "MICAD_SOCKET"), layers: input(t, "MICAD_LAYERS"), plugins: plugins}
	for _, name := range plugins {
		d.layouts = append(d.layouts, input(t, strings.ToUpper(name)+"_LAYOUT"))
	}
	var err error
	d.starter, err = confine.New(confine.Config{
		Program: input(t, "DEVICE_READER"), Cgroup: "/sys/fs/cgroup/mica-display-test", MemoryBytes: 1 << 30, Users: confine.Users{First: 200000, Count: 64},
	})
	require.NoError(t, err)
	t.Cleanup(d.starter.Close)
	return d
}

// devices are those of the plugins.
func (d *realDesks) devices() []string {
	var all []string
	for _, name := range d.plugins {
		all = append(all, pluginDevices[name]...)
	}
	return all
}

// deviceWait is how long a VM's devices may take from its start, or from a driver's end, until they are up.
const deviceWait = 2 * time.Minute

// realDesk is one of them, with the VM it is and what the plugins were built on.
type realDesk struct {
	*servedComputer
	vm   string
	base plugin.Base
	// guest is the node API, as a client on the node reaches it.
	guest wire.Endpoint
	// statuses are what the Sandbox says of its plugins.
	statuses func(*testing.T) []pluginStatus
	// up waits until every device is up, as after one whose driver was ended.
	up func(*testing.T)
}

// desk is a Sandbox whose list turns the devices on, each with its driver's defaults.
func (d *realDesks) desk(t *testing.T) *realDesk {
	t.Helper()
	var list []any
	var base plugin.Base
	for i, name := range d.plugins {
		digest, on := d.layouts.plugin(t, d.layouts[i], base.Image)
		base = on
		devices := map[string]any{}
		for _, device := range pluginDevices[name] {
			devices[device] = map[string]any{}
		}
		list = append(list, map[string]any{"name": name, "ref": "registry.example/" + name + "@" + digest, "devices": devices})
	}
	s, shim := newRealShim(t, d.socket)
	vm := startRealPod(t, s.client, shim, base.Image)
	t.Cleanup(shim.Close)

	computers := NewComputers(shim, ComputerOptions{Start: Confined(d.starter), MemoryBytes: 64 << 20, Sockets: map[string]string{testHandler: d.socket}}, testLog())
	t.Cleanup(computers.Close)
	annotation, err := json.Marshal(list)
	require.NoError(t, err)
	sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		testSandbox: {ResourceVersion: "1", Annotations: map[string]string{annotationPlugins: string(annotation)}},
	}}
	// micad attaches the layers of one directory, where the plugins of each of these node agents go.
	dir, err := os.MkdirTemp(filepath.Dir(d.layers), "plugins-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, os.Symlink(d.layers, filepath.Join(dir, "sha256")))
	plugins, err := NewPlugins(shim, sandboxes, &fakeTemplates{}, PluginOptions{Registry: d.layouts, Policies: &fakePolicy{}, Dir: dir, Computers: computers}, testLog())
	require.NoError(t, err)
	clear(plugins.known) // The others' VMs use what is there.

	key := shim.heldVMs()[testSandbox].key
	up := func(t *testing.T) {
		t.Helper()
		down := func(device string) bool { return !computers.states(key)[device].Up }
		for end := time.Now().Add(deviceWait); slices.ContainsFunc(d.devices(), down); time.Sleep(100 * time.Millisecond) {
			plugins.pass(t.Context())
			require.True(t, time.Now().Before(end), "the devices are not up: %v\n%s", computers.states(key), sandboxes.objects[testSandbox].Annotations[AnnotationPluginsStatus])
		}
	}
	up(t)
	plugins.puller.wait()

	s.serve(t, shim, true)
	statuses := func(t *testing.T) (all []pluginStatus) {
		t.Helper()
		plugins.pass(t.Context())
		require.NoError(t, json.Unmarshal([]byte(sandboxes.objects[testSandbox].Annotations[AnnotationPluginsStatus]), &all))
		return all
	}
	r := &realDesk{servedComputer: s, vm: vm, base: base, guest: s.listen(t, true), statuses: statuses, up: up}
	s.give = func(cfg *computertest.Config) {
		cfg.ClickAt, cfg.KnowsCauses = &pointerv1alpha1.Position{X: 20, Y: 40}, true
		toDriver := func(does string) func(string) {
			return func(capability string) {
				kind, _, _ := strings.Cut(capability, "/")
				require.Equal(t, "ended\n", startInGuest(t, r.guest, fmt.Sprintf(toItsDriver, kind, does)).stdout(1), "the driver of the %s", kind)
			}
		}
		cfg.EndDevice = toDriver("kill -9 $p")
		// One that answers nothing is ended by nobody in the guest.
		cfg.StallDevice = toDriver("kill -STOP $p; { sleep 5; kill -9 $p; } &")
	}
	return r
}

// write writes a file of the guest.
func (r *realDesk) write(t *testing.T, path string, data []byte) {
	t.Helper()
	put := callComputer(t, r.guest, suitePerson, http.MethodPut, "file?path="+url.QueryEscape(path), string(data))
	require.Equal(t, http.StatusNoContent, put.StatusCode)
}

// windows are, for each plugin with a screen, the variable that names a program with a window on such a
// screen, and what the program finds the screen by.
var windows = map[string]struct{ program, finds string }{
	"display": {"DISPLAY_WINDOW", "DISPLAY=:1"},
	"wayland": {"WAYLAND_WINDOW", "WAYLAND_DISPLAY=/run/mica-wayland/screen.d/wayland-1"},
}

// computer is a desk whose screen, that of the first plugin, shows a program that changes with each click
// and key.
func (d *realDesks) computer(t *testing.T) *servedComputer {
	t.Helper()
	r := d.desk(t)
	window := windows[d.plugins[0]]
	program, err := os.ReadFile(input(t, window.program))
	require.NoError(t, err)
	r.write(t, "/tmp/window", program)
	require.Equal(t, "shown\n", startInGuest(t, r.guest, "chmod +x /tmp/window && "+window.finds+" exec /tmp/window").stdout(1))
	return r.servedComputer
}

// toItsDriver does something to the program that drives a kind of device, and to none of those it started.
const toItsDriver = `for p in /proc/[0-9]*; do
  read -r _ comm _ parent _ <$p/stat || continue
  case $comm in "(mica-device-dri)") ;; *) continue ;; esac
  grep -qzx %s $p/cmdline || continue
  read -r _ of _ </proc/$parent/stat
  [ "$of" = "$comm" ] || { p=${p#/proc/}; %s
  echo ended; }
done 2>/dev/null`

// inGuest is a shell script that runs in a computer.
type inGuest struct {
	t      *testing.T
	events *json.Decoder
}

func startInGuest(t *testing.T, at wire.Endpoint, script string) *inGuest {
	t.Helper()
	body, err := json.Marshal(map[string]any{"command": []string{"/bin/sh", "-c", script}})
	require.NoError(t, err)
	resp := callComputer(t, at, suitePerson, http.MethodPost, "exec", string(body))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return &inGuest{t, json.NewDecoder(resp.Body)}
}

// stdout answers what the script prints until it printed that many lines.
func (g *inGuest) stdout(lines int) string {
	g.t.Helper()
	printed := map[string]string{}
	for strings.Count(printed["stdout"], "\n") < lines {
		var e struct {
			Stream string          `json:"stream"`
			Data   []byte          `json:"data"`
			Exit   json.RawMessage `json:"exit"`
		}
		require.NoError(g.t, g.events.Decode(&e))
		require.Nil(g.t, e.Exit, "it ended with %s after %q", e.Exit, printed)
		printed[e.Stream] += string(e.Data)
	}
	return printed["stdout"]
}

// passes has the devices of the plugin with that screen pass the contract's suite on both bindings.
func passes(t *testing.T, screen string) {
	desks := newRealDesks(t, screen)
	for name, onSocket := range map[string]bool{"unix": true, "websocket": false} {
		t.Run(name, func(t *testing.T) { checkSessions(t, onSocket, desks.computer, desks.devices()...) })
	}
}

// The whole way, from a Sandbox's list to a picture of its screen: the display plugin's own drivers, in a
// VM, pass the contract's suite for a computer with a monitor, a pointer and a keyboard.
func TestDisplayPlugin_PassesTheComputerContract(t *testing.T) { passes(t, "display") }

// The same suite, with the screen of a Wayland compositor.
func TestWaylandPlugin_PassesTheComputerContract(t *testing.T) { passes(t, "wayland") }

// A computer has one driver of a device, so of the two plugins with a screen the later one's devices stay
// off, whichever it is, and its status says which plugin has them (DC-1).
func TestWaylandPlugin_AndTheDisplayPluginShareNoComputer(t *testing.T) {
	for _, order := range [][]string{{"display", "wayland"}, {"wayland", "display"}} {
		t.Run(order[1]+" is the later", func(t *testing.T) {
			first, later := order[0], order[1]
			r := newRealDesks(t, order...).desk(t)
			said := map[string]pluginStatus{}
			for _, s := range r.statuses(t) {
				said[s.Name] = s
			}
			assert.Equal(t, PluginApplied, said[first].State, said[first].Message)
			assert.Equal(t, []any{PluginFailed, ReasonDeviceRefused}, []any{said[later].State, said[later].Reason}, said[later].Message)
			for _, device := range pluginDevices[later] {
				assert.Contains(t, said[first].Message, device+" is up")
				kind, _, _ := strings.Cut(device, "/")
				assert.Contains(t, said[later].Message, fmt.Sprintf("the plugins %s and %s both have a driver of the %s", first, later, kind))
			}
			// The first plugin's drivers are the ones that run.
			drives := map[string]string{"display": "", "wayland": "wayland "}[first]
			ran := startInGuest(t, r.guest, `for p in /proc/[0-9]*; do
  case $(readlink $p/exe) in */mica-device-driver) tr '\0' ' ' <$p/cmdline; echo; esac
done 2>/dev/null | sed 's/.*mica-device-driver //' | sort -u`).stdout(3)
			assert.Equal(t, fmt.Sprintf("%[1]skeyboard --port 1103 \n%[1]smonitor --port 1101 \n%[1]spointer --port 1102 \n", drives), ran)
		})
	}
}

// times are how long something took, each time it was done.
type times []time.Duration

func (d times) String() string {
	slices.Sort(d)
	at := func(percent int) time.Duration { return d[(len(d)*percent+99)/100-1].Round(100 * time.Microsecond) }
	return fmt.Sprintf("p50 %v, p95 %v, p99 %v, most %v, of %d", at(50), at(95), at(99), at(100), len(d))
}

func TestDisplayPlugin_SaysHowLongAClickAndAWakeTakeToBeSeen(t *testing.T) {
	saysHowLongAClickAndAWakeTakeToBeSeen(t, "display")
}

func TestWaylandPlugin_SaysHowLongAClickAndAWakeTakeToBeSeen(t *testing.T) {
	saysHowLongAClickAndAWakeTakeToBeSeen(t, "wayland")
}

// How long a click takes until the client has a picture that names it, and a wake until the client has the
// first picture after it. It holds no bound, since the machines it runs on do other work too: the lines it
// logs are for a quiet one.
func saysHowLongAClickAndAWakeTakeToBeSeen(t *testing.T, screen string) {
	desks := newRealDesks(t, screen)
	for _, way := range []struct {
		name     string
		onSocket bool
		format   monitorv1alpha1.Format
	}{
		{"60", true, monitorv1alpha1.Format_FORMAT_XRGB8888},
		{"60-again", true, monitorv1alpha1.Format_FORMAT_XRGB8888},
	} {
		t.Run(way.name, func(t *testing.T) {
			s := desks.computer(t)
			at := s.listen(t, way.onSocket)
			if screen == "wayland" {
				rate, _, _ := strings.Cut(way.name, "-")
				said := startInGuest(t, at, "export SWAYSOCK=/run/mica-wayland/screen.d/control/sway; swaymsg -- output HEADLESS-1 mode --custom 1280x800@"+rate+"Hz >&2; swaymsg -t get_outputs | grep refresh | head -1").stdout(1)
				t.Logf("asked for %s Hz: %s", rate, said)
			}
			c, opened := openSession(t, at, suiteAgent), time.Now()
			m := c.media()
			acquire := func(a *computerv1alpha1.Acquire) string {
				a.Role, a.Ttl = roleAgent, durationpb.New(time.Minute)
				return c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: a}}).GetAcquired().GetLease()
			}
			pointer := acquire(&computerv1alpha1.Acquire{Capability: aPointer, Mode: computerv1alpha1.Mode_MODE_CONTROL})
			acquire(&computerv1alpha1.Acquire{Capability: aMonitor, Mode: computerv1alpha1.Mode_MODE_WATCH, Watch: &computerv1alpha1.Acquire_Monitor{Monitor: &monitorv1alpha1.Watch{Formats: []monitorv1alpha1.Format{way.format}}}})
			// picture waits for one that shows what it is asked for, and answers it as an observation.
			picture := func(shows func(*computerv1alpha1.EventHeader) bool) uint64 {
				for {
					e := m.receive().GetEvent()
					if e.GetFrame() == nil {
						continue
					}
					if slot := e.GetFrame().GetSlot(); slot != nil {
						m.send(&computerv1alpha1.MediaRequest{Id: 2, Request: &computerv1alpha1.MediaRequest_ReleaseSlot{ReleaseSlot: &computerv1alpha1.ReleaseSlot{Pool: slot.GetPool(), Slot: slot.GetSlot()}}})
					}
					if shows(e.GetHeader()) {
						return e.GetObservation()
					}
				}
			}
			seen := picture(func(*computerv1alpha1.EventHeader) bool { return true })

			var clicks times
			for n := range uint32(200) {
				key := fmt.Sprint("click-", n)
				act := &computerv1alpha1.Act{Lease: pointer, Key: key, Observation: seen, Epoch: c.welcome.GetEpoch(), ExpiresNs: c.welcome.GetNowNs() + uint64(time.Since(opened)+sessionWait), Action: &computerv1alpha1.Act_Pointer{Pointer: &pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Click{Click: &pointerv1alpha1.Click{
					At: &pointerv1alpha1.Position{X: 20 + n%40*10, Y: 40 + n/40*10}, Button: 272,
				}}}}}
				began := time.Now()
				c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Act{Act: act}})
				seen = picture(func(h *computerv1alpha1.EventHeader) bool {
					return slices.ContainsFunc(h.GetCauses(), func(cause *computerv1alpha1.Cause) bool { return cause.GetAction() == key })
				})
				clicks = append(clicks, time.Since(began))
				if n%20 == 0 {
					c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Renew{Renew: &computerv1alpha1.Renew{Token: suiteAgent}}})
				}
			}
			t.Logf("%s, %s: from a click until the client has its picture: %v", screen, way.name, clicks)

			var wakes times
			for n := range 20 {
				slept := describeComputer(t, at).GetState().GetGeneration()
				require.Equal(t, http.StatusOK, callComputer(t, at, suitePerson, http.MethodPost, "pause", "").StatusCode)
				c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Renew{Renew: &computerv1alpha1.Renew{Token: suiteAgent}}})
				began := time.Now()
				require.Equal(t, http.StatusOK, callComputer(t, at, suitePerson, http.MethodPost, "wake", "").StatusCode)
				woke := time.Since(began)
				picture(func(h *computerv1alpha1.EventHeader) bool { return h.GetGeneration() > slept })
				wakes = append(wakes, time.Since(began))
				t.Logf("wake %d: answered after %v, seen after %v", n, woke, wakes[len(wakes)-1])
				if wakes[len(wakes)-1] > 350*time.Millisecond || n == 5 {
					t.Logf("trace of wake %d:\n%s", n, startInGuest(t, at, "{ date +%s.%N; cat /proc/uptime; dmesg | tail -5; echo ==; tail -n 70 /run/mica-wayland/trace; echo; yes -- | head -100; } | head -100; sleep 1").stdout(100))
				}
			}
			t.Logf("%s, %s: from a wake until the client has the first picture after it: %v", screen, way.name, wakes)
		})
	}
}
