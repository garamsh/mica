// Command spike is the check behind the ADR of garamsh/mica#1572: a DRA driver that gives one
// container of a Pod a directory with a Unix socket in it. "spike driver" is the driver and, in the
// gateway's place, what listens; "spike dial" is a container that reads its socket every second.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
)

const (
	name  = "gateway-socket.spike.garam.sh"
	doors = "/run/spike/doors"
	kept  = "/var/lib/kubelet/plugins/" + name + "/doors"
	inBox = "/run/sandbox/gateway"
)

type driver struct {
	mu   sync.Mutex
	open map[types.UID]net.Listener
}

func (d *driver) HandleError(_ context.Context, err error, msg string) { log.Println(msg, err) }

func (d *driver) WatchHealthStatus(context.Context, chan<- kubeletplugin.DeviceHealthReport) error {
	return kubeletplugin.ErrHealthNotSupported
}

// door makes the claim's directory, its socket and its CDI device.
func (d *driver) door(uid types.UID, policy string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.open[uid] != nil {
		return nil
	}
	dir := filepath.Join(doors, string(uid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	sock := filepath.Join(dir, "gateway.sock")
	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	if err := os.Chmod(sock, 0o666); err != nil {
		return err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			fmt.Fprintf(c, "%s\n", policy)
			c.Close()
		}
	}()
	spec, err := json.Marshal(map[string]any{
		"cdiVersion": "0.6.0", "kind": "spike.garam.sh/gateway",
		"devices": []any{map[string]any{"name": string(uid), "containerEdits": map[string]any{
			"mounts": []any{map[string]any{"hostPath": dir, "containerPath": inBox,
				"options": []string{"ro", "bind", "nosuid", "nodev", "noexec"}}}}}},
	})
	if err != nil {
		return err
	}
	tmp := "/var/run/cdi/." + string(uid)
	if err := os.WriteFile(tmp, spec, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, "/var/run/cdi/spike-"+string(uid)+".json"); err != nil {
		return err
	}
	d.open[uid] = l
	return os.WriteFile(filepath.Join(kept, string(uid)), []byte(policy), 0o600)
}

func (d *driver) PrepareResourceClaims(_ context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	out := map[types.UID]kubeletplugin.PrepareResult{}
	for _, c := range claims {
		var p struct{ EgressPolicy string }
		for _, conf := range c.Status.Allocation.Devices.Config {
			if conf.Opaque != nil && conf.Opaque.Driver == name {
				if err := json.Unmarshal(conf.Opaque.Parameters.Raw, &p); err != nil {
					return nil, err
				}
			}
		}
		log.Println("prepare", c.Name, c.UID, p.EgressPolicy, "reserved for", c.Status.ReservedFor)
		if err := d.door(c.UID, p.EgressPolicy); err != nil {
			out[c.UID] = kubeletplugin.PrepareResult{Err: err}
			continue
		}
		r := c.Status.Allocation.Devices.Results[0]
		out[c.UID] = kubeletplugin.PrepareResult{Devices: []kubeletplugin.Device{{Requests: []string{r.Request}, PoolName: r.Pool,
			DeviceName: r.Device, CDIDeviceIDs: []string{"spike.garam.sh/gateway=" + string(c.UID)}}}}
	}
	return out, nil
}

func (d *driver) UnprepareResourceClaims(_ context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[types.UID]error{}
	for _, c := range claims {
		log.Println("unprepare", c.Name, c.UID)
		if l := d.open[c.UID]; l != nil {
			l.Close()
			delete(d.open, c.UID)
		}
		_ = os.Remove("/var/run/cdi/spike-" + string(c.UID) + ".json")
		_ = os.RemoveAll(filepath.Join(doors, string(c.UID)))
		_ = os.Remove(filepath.Join(kept, string(c.UID)))
		out[c.UID] = nil
	}
	return out, nil
}

func serve(ctx context.Context) error {
	for dir, mode := range map[string]os.FileMode{doors: 0o700, kept: 0o700} {
		if err := os.MkdirAll(dir, mode); err != nil {
			return err
		}
		if err := os.Chmod(dir, mode); err != nil {
			return err
		}
	}
	d := &driver{open: map[types.UID]net.Listener{}}
	old, err := os.ReadDir(kept)
	if err != nil {
		return err
	}
	for _, f := range old {
		policy, err := os.ReadFile(filepath.Join(kept, f.Name()))
		if err != nil {
			return err
		}
		log.Println("restore", f.Name(), string(policy))
		if err := d.door(types.UID(f.Name()), string(policy)); err != nil {
			return err
		}
	}
	conf, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	client, err := kubernetes.NewForConfig(conf)
	if err != nil {
		return err
	}
	node := os.Getenv("NODE_NAME")
	h, err := kubeletplugin.Start(ctx, d, kubeletplugin.KubeClient(client), kubeletplugin.NodeName(node), kubeletplugin.DriverName(name), kubeletplugin.HealthService(false),
		kubeletplugin.PluginDataDirectoryPath("/var/lib/kubelet/plugins/"+name))
	if err != nil {
		return err
	}
	defer h.Stop()
	var devices []resourceapi.Device
	for i := range 8 {
		devices = append(devices, resourceapi.Device{Name: fmt.Sprintf("door-%d", i)})
	}
	err = h.PublishResources(ctx, resourceslice.DriverResources{Pools: map[string]resourceslice.Pool{node: {Slices: []resourceslice.Slice{{Devices: devices}}}}})
	if err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

// dial prints what the container's socket says, "none" where the container has no such directory.
func dial() string {
	if _, err := os.Stat(inBox); err != nil {
		return "none"
	}
	c, err := net.DialTimeout("unix", inBox+"/gateway.sock", time.Second)
	if err != nil {
		return "closed: " + err.Error()
	}
	defer c.Close()
	b, err := io.ReadAll(c)
	if err != nil {
		return "closed: " + err.Error()
	}
	return string(b)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	switch os.Args[1] {
	case "driver":
		if err := serve(ctx); err != nil {
			log.Fatal(err)
		}
	case "once":
		fmt.Println(dial())
	case "write":
		fmt.Println(os.WriteFile(inBox+"/x", nil, 0o644))
	case "wait":
		<-ctx.Done()
	}
}
