// Command spike is the check behind the ADR of garamsh/mica#1572: a CSI driver for ephemeral inline
// volumes that gives one container of a Pod a directory with a Unix socket in it. "spike driver" is
// the driver and, in the gateway's place, what listens; "spike once" says what a container's socket
// answers: the policy, the Pod's uid and the container's name.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	name   = "gateway-socket.spike.garam.sh"
	plugin = "/var/lib/kubelet/plugins/" + name
	pods   = "/var/lib/kubelet/pods/"
	doors  = "/run/spike/doors"
	kept   = plugin + "/doors"
	inBox  = "/run/sandbox/gateway"
)

// box is who a door is for, and where it is mounted.
type box struct{ Policy, Pod, Container, Volume, Target string }

func (b box) id() string {
	return fmt.Sprintf("c-%x", sha256.Sum256([]byte(b.Pod+"/"+b.Container)))[:34]
}

type driver struct {
	csi.UnimplementedIdentityServer
	csi.UnimplementedNodeServer
	api  kubernetes.Interface
	node string
	mu   sync.Mutex
	open map[string]net.Listener
}

func (d *driver) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{Name: name, VendorVersion: "spike"}, nil
}

func (d *driver) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	return &csi.GetPluginCapabilitiesResponse{}, nil
}

func (d *driver) Probe(context.Context, *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{}, nil
}

func (d *driver) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: d.node}, nil
}

func (d *driver) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{}, nil
}

// container is the one container of pod that mounts volume.
func container(pod *corev1.Pod, volume string) (string, error) {
	found := ""
	for _, c := range append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...) {
		for _, m := range c.VolumeMounts {
			if m.Name != volume {
				continue
			}
			if found != "" {
				return "", fmt.Errorf("the volume %s is mounted more than once", volume)
			}
			if m.SubPath != "" || m.SubPathExpr != "" {
				return "", fmt.Errorf("the volume %s is mounted by a part of it", volume)
			}
			found = c.Name
		}
	}
	if found == "" {
		return "", fmt.Errorf("no container mounts the volume %s", volume)
	}
	return found, nil
}

// wanted reads from the request and the API server who the door is for.
func (d *driver) wanted(ctx context.Context, r *csi.NodePublishVolumeRequest) (box, error) {
	b := box{Target: r.GetTargetPath()}
	said := map[string]string{}
	for k, v := range r.GetVolumeContext() {
		if rest, ok := strings.CutPrefix(k, "csi.storage.k8s.io/"); ok {
			said[rest] = v
		} else if k != "egressPolicy" {
			return b, fmt.Errorf("the volume has the attribute %q", k)
		}
	}
	b.Policy, b.Pod = r.GetVolumeContext()["egressPolicy"], said["pod.uid"]
	rest, ok := strings.CutPrefix(b.Target, pods+b.Pod+"/volumes/kubernetes.io~csi/")
	b.Volume, _ = strings.CutSuffix(rest, "/mount")
	switch {
	case said["ephemeral"] != "true" || b.Pod == "" || b.Policy == "":
		return b, errors.New("no ephemeral volume of a Pod that names an egressPolicy")
	case !ok || b.Volume == rest || strings.Contains(b.Volume, "/"):
		return b, fmt.Errorf("the target %q is no volume of the Pod", b.Target)
	case !r.GetReadonly() || len(r.GetSecrets()) > 0:
		return b, errors.New("the volume is not read-only, or names a Secret")
	}
	pod, err := d.api.CoreV1().Pods(said["pod.namespace"]).Get(ctx, said["pod.name"], metav1.GetOptions{})
	if err != nil {
		return b, err
	}
	if string(pod.UID) != b.Pod || pod.Spec.NodeName != d.node {
		return b, errors.New("the Pod is another now")
	}
	b.Container, err = container(pod, b.Volume)
	return b, err
}

// listen makes the box's directory and its socket.
func (d *driver) listen(b box) error {
	if d.open[b.id()] != nil {
		return nil
	}
	dir := filepath.Join(doors, b.id())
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
			fmt.Fprintf(c, "%s %s %s", b.Policy, b.Pod, b.Container)
			c.Close()
		}
	}()
	d.open[b.id()] = l
	return nil
}

// mounted is how many mounts are at target.
func mounted(target string) (int, error) {
	all, err := os.ReadFile("/proc/self/mountinfo")
	n := 0
	for line := range strings.Lines(string(all)) {
		if f := strings.Fields(line); len(f) > 4 && f[4] == target {
			n++
		}
	}
	return n, err
}

func (d *driver) NodePublishVolume(ctx context.Context, r *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := d.wanted(ctx, r)
	log.Printf("publish %+v: %v", b, err)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := d.publish(r.GetVolumeId(), b); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

func (d *driver) publish(volume string, b box) error {
	said, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(kept, volume), said, 0o600); err != nil {
		return err
	}
	if err := d.listen(b); err != nil {
		return err
	}
	if n, err := mounted(b.Target); n > 0 || err != nil {
		return err
	}
	if err := os.MkdirAll(b.Target, 0o750); err != nil {
		return err
	}
	if err := unix.Mount(filepath.Join(doors, b.id()), b.Target, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	return unix.Mount("", b.Target, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
}

func (d *driver) NodeUnpublishVolume(_ context.Context, r *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	log.Println("unpublish", r.GetVolumeId(), r.GetTargetPath())
	if err := d.unpublish(r.GetVolumeId(), r.GetTargetPath()); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (d *driver) unpublish(volume, target string) error {
	record := filepath.Join(kept, volume)
	if said, err := os.ReadFile(record); err == nil {
		var b box
		if err := json.Unmarshal(said, &b); err != nil {
			return err
		}
		if l := d.open[b.id()]; l != nil {
			l.Close()
			delete(d.open, b.id())
		}
		if err := os.RemoveAll(filepath.Join(doors, b.id())); err != nil {
			return err
		}
	}
	for {
		n, err := mounted(target)
		if err != nil {
			return err
		}
		if n == 0 {
			break
		}
		if err := unix.Unmount(target, unix.UMOUNT_NOFOLLOW); err != nil {
			return err
		}
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(record); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func serve(ctx context.Context) error {
	for _, dir := range []string{doors, kept} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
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
	d := &driver{api: client, node: os.Getenv("NODE_NAME"), open: map[string]net.Listener{}}
	// The doors of a run before listen again. Mounts are the kubelet's to ask for.
	old, err := os.ReadDir(kept)
	if err != nil {
		return err
	}
	for _, f := range old {
		said, err := os.ReadFile(filepath.Join(kept, f.Name()))
		if err != nil {
			return err
		}
		var b box
		if err := json.Unmarshal(said, &b); err != nil {
			return err
		}
		n, err := mounted(b.Target)
		log.Printf("restore %+v: %d mounts, %v", b, n, err)
		if err := d.listen(b); err != nil {
			return err
		}
	}
	sock := plugin + "/csi.sock"
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	s := grpc.NewServer()
	csi.RegisterIdentityServer(s, d)
	csi.RegisterNodeServer(s, d)
	go func() { <-ctx.Done(); s.Stop() }()
	return s.Serve(l)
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
