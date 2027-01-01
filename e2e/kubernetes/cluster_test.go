//go:build kubernetes_real || kubernetes_upgrade

package kubernetes_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// Two images whose files a busybox lists alike. A MICA image is named by its digest. registry.sh
	// serves them from the machine itself, copied from Docker Hub's library.
	busybox = "registry.test:5443/library/busybox@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028"
	alpine  = "registry.test:5443/library/alpine@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f"

	suspendAnnotation  = "sandbox.garam.sh/suspend-snapshot"
	releasedAnnotation = "sandbox.garam.sh/suspend-released"

	// stepBound is how long one step of the cluster may take, a first pull and boot included.
	stepBound = 4 * time.Minute
)

type object = map[string]any

var errRuns = errors.New("it still runs")

func TestMain(m *testing.M) {
	if os.Getenv("MICA_DISPOSABLE_MACHINE") != "1" || os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "the tests mount filesystems and end programs of the node node.sh made: run make test-kubernetes or test-kubernetes-upgrade on a machine that is thrown away")
		os.Exit(1)
	}
	class, _ := json.Marshal(object{
		"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass", "metadata": object{"name": "disk"},
		"provisioner": "kubernetes.io/no-provisioner", "volumeBindingMode": "WaitForFirstConsumer",
	})
	if out, err := run(string(class), "kubectl", "apply", "-f", "-"); err != nil {
		fmt.Fprintln(os.Stderr, out, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// run runs a program with a bound of a step's and answers what it printed.
func run(stdin, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), stepBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

func must(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := run("", name, args...)
	require.NoError(t, err, "%s", out)
	return out
}

func apply(t *testing.T, o object) {
	t.Helper()
	doc, err := json.Marshal(o)
	require.NoError(t, err)
	out, err := run(string(doc), "kubectl", "apply", "-f", "-")
	require.NoError(t, err, "%s", out)
}

// eventually waits for what done answers, with the last reason it did not in the failure.
func eventually(t *testing.T, what string, done func() error) {
	t.Helper()
	var err error
	for end := time.Now().Add(stepBound); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if err = done(); err == nil {
			return
		}
	}
	require.NoError(t, err, "%s", what)
}

// volume is a PersistentVolume of the kind local on an ext4 of its own, as a disk of the node is,
// and the claim of the same name bound to it.
type volume struct{ name, image, path string }

func newVolume(t *testing.T, name string) *volume {
	t.Helper()
	v := &volume{name: name, image: "/var/lib/mica-e2e/" + name + ".img", path: "/mnt/mica-e2e/" + name}
	must(t, "truncate", "-s", "1G", v.image)
	must(t, "mkfs.ext4", "-q", v.image)
	require.NoError(t, os.MkdirAll(v.path, 0o755))
	must(t, "mount", "-o", "loop", v.image, v.path)
	node := strings.TrimSpace(must(t, "kubectl", "get", "nodes", "-o", "jsonpath={.items[0].metadata.name}"))
	size, modes := object{"storage": "1Gi"}, []string{"ReadWriteOnce"}
	apply(t, object{"apiVersion": "v1", "kind": "PersistentVolume", "metadata": object{"name": name}, "spec": object{
		"capacity": size, "accessModes": modes, "storageClassName": "disk", "persistentVolumeReclaimPolicy": "Retain",
		"local": object{"path": v.path},
		"nodeAffinity": object{"required": object{"nodeSelectorTerms": []object{{"matchExpressions": []object{
			{"key": "kubernetes.io/hostname", "operator": "In", "values": []string{node}},
		}}}}},
	}})
	apply(t, object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": object{"name": name}, "spec": object{
		"accessModes": modes, "storageClassName": "disk", "volumeName": name, "resources": object{"requests": size},
	}})
	return v
}

// requireFree requires that nothing of the node holds the volume: with its own mount taken away, the
// last user of the loop device is gone. It is mounted again for the next Pod.
func (v *volume) requireFree(t *testing.T) {
	t.Helper()
	require.NotEmpty(t, must(t, "losetup", "-j", v.image), "the setup: the volume has a loop device")
	must(t, "umount", v.path)
	eventually(t, "the volume is free", func() error {
		out, err := run("", "losetup", "-j", v.image)
		if err == nil && out != "" {
			err = fmt.Errorf("still in use: %s", out)
		}
		return err
	})
	must(t, "e2fsck", "-fn", v.image)
	must(t, "mount", "-o", "loop", v.image, v.path)
}

// counter counts in the memory of its VM alone, and ends at a SIGTERM.
const counter = `trap 'exit 0' TERM; n=0; while :; do n=$((n+1)); echo $n >/memory/next; mv /memory/next /memory/count; sleep 1 & wait $!; done`

// tree makes files of several modes, links and a directory with a sticky bit, and syncs none.
const tree = `cd /workspace; umask 022
mkdir -p a/b; echo one >a/one; chmod 640 a/one; echo run >a/b/run; chmod 755 a/b/run
echo shared >shared; chmod 666 shared; ln -s ../one a/b/link; ln -s /nowhere dangling; ln a/one hard
mkdir all; chmod 1777 all; echo mine >private; chmod 600 private`

// listTree prints each entry's kind, mode, owner, size and link, and the contents every user may read.
const listTree = `cd /workspace; find . | sort | while read -r f; do stat -c '%n %F %a %u:%g %h %s' "$f"; if [ -L "$f" ]; then readlink "$f"; fi; done; cat shared a/b/run`

// podSpec is a Pod of mica-light that runs as uid with /workspace in the claim, or in an emptyDir for
// none. It has no fsGroup.
func podSpec(image string, uid int, claim string) object {
	work := object{"name": "work", "emptyDir": object{}}
	if claim != "" {
		work = object{"name": "work", "persistentVolumeClaim": object{"claimName": claim}}
	}
	size := object{"cpu": "250m", "memory": "256Mi"}
	return object{
		"runtimeClassName": "mica-light", "automountServiceAccountToken": false,
		"securityContext": object{"runAsNonRoot": true, "runAsUser": uid, "runAsGroup": uid},
		"containers": []object{{
			"name": "main", "image": image, "command": []string{"sh", "-c", counter},
			"resources":    object{"requests": size, "limits": size},
			"volumeMounts": []object{{"name": "work", "mountPath": "/workspace"}, {"name": "memory", "mountPath": "/memory"}},
		}},
		"volumes": []object{work, {"name": "memory", "emptyDir": object{"medium": "Memory"}}},
	}
}

// describeOnFailure has a failed test say what the cluster knows of the Pod.
func describeOnFailure(t *testing.T, name string) {
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := run("", "kubectl", "describe", "pod", name)
			box, _ := run("", "kubectl", "get", "sandbox", name, "-o", "yaml")
			t.Logf("%s\n%s", out, box)
		}
	})
}

// startPod runs a Pod of its own, no Sandbox's, and answers its uid once it is ready.
func startPod(t *testing.T, name string, spec object) string {
	t.Helper()
	describeOnFailure(t, name)
	apply(t, object{"apiVersion": "v1", "kind": "Pod", "metadata": object{"name": name}, "spec": spec})
	return ready(t, name)
}

// startSandbox runs a Sandbox, whose Pod has its name.
func startSandbox(t *testing.T, name string, spec object) string {
	t.Helper()
	describeOnFailure(t, name)
	apply(t, object{"apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox", "metadata": object{"name": name}, "spec": object{
		"operatingMode": "Running", "podTemplate": object{"spec": spec},
	}})
	return ready(t, name)
}

// ready waits for the Pod to be ready and answers its uid.
func ready(t *testing.T, name string) string {
	t.Helper()
	var uid string
	eventually(t, "the Pod "+name+" is ready", func() error {
		out, err := run("", "kubectl", "get", "pod", name, "-o", `jsonpath={.metadata.uid} {.metadata.deletionTimestamp}/{.status.conditions[?(@.type=="Ready")].status}`)
		if err != nil {
			return err
		}
		var status string
		if _, err := fmt.Sscan(out, &uid, &status); err != nil || status != "/True" {
			return fmt.Errorf("the Pod is %q", out)
		}
		return nil
	})
	return uid
}

func gone(t *testing.T, name string) {
	t.Helper()
	must(t, "kubectl", "wait", "--for=delete", "pod/"+name, "--timeout=200s")
}

func deletePod(t *testing.T, name string) {
	t.Helper()
	must(t, "kubectl", "delete", "pod", name, "--timeout=200s")
}

func patch(t *testing.T, name string, change object) {
	t.Helper()
	doc, err := json.Marshal(change)
	require.NoError(t, err)
	must(t, "kubectl", "patch", "sandbox", name, "--type=merge", "-p", string(doc))
}

// suspend makes the Sandbox Suspended with the podTemplate spec, or its own for nil, and waits until
// its Pod is gone and its VM's memory kept: with a spec, which is a change, until that memory is
// released (ADR 0225).
func suspend(t *testing.T, name string, spec object) {
	t.Helper()
	change := object{"operatingMode": "Suspended"}
	if spec != nil {
		change["podTemplate"] = object{"spec": spec}
	}
	patch(t, name, object{"spec": change})
	gone(t, name)
	if spec == nil {
		require.NotEmpty(t, annotation(t, name, suspendAnnotation), "the memory of the VM is kept")
		return
	}
	released(t, name)
}

// released waits until mica-controller has let the changed Sandbox go: no suspend annotation, the
// released one in its place, no pin on the podTemplate, which had no affinity of its own, and the
// Sandbox's event.
func released(t *testing.T, name string) {
	t.Helper()
	uid := must(t, "kubectl", "get", "sandbox", name, "-o", "jsonpath={.metadata.uid}")
	eventually(t, "the suspend snapshot of "+name+" is released", func() error {
		kept, left := annotation(t, name, suspendAnnotation), annotation(t, name, releasedAnnotation)
		pin := must(t, "kubectl", "get", "sandbox", name, "-o", "jsonpath={.spec.podTemplate.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution}")
		events := eventsOf(t, uid)
		if kept != "" || left == "" || pin != "" || !strings.Contains(events, "Warning SuspendSnapshotDiscarded: the podTemplate no longer declares") {
			return fmt.Errorf("the suspend annotation is %q, the released one %q, the pin %q and the events %q", kept, left, pin, events)
		}
		return nil
	})
}

func resume(t *testing.T, name string) string {
	t.Helper()
	patch(t, name, object{"spec": object{"operatingMode": "Running"}})
	return ready(t, name)
}

func annotation(t *testing.T, name, key string) string {
	t.Helper()
	return must(t, "kubectl", "get", "sandbox", name, "-o", "jsonpath={.metadata.annotations."+strings.ReplaceAll(key, ".", `\.`)+"}")
}

// sh runs a script in the Pod's container.
func sh(t *testing.T, pod, script string) string {
	t.Helper()
	return must(t, "kubectl", "exec", pod, "--", "sh", "-ec", script)
}

// bootID is another one after each boot of a VM and the same after a restore.
func bootID(t *testing.T, pod string) string {
	t.Helper()
	return sh(t, pod, "cat /proc/sys/kernel/random/boot_id")
}

func count(t *testing.T, pod string) int {
	t.Helper()
	var n int
	_, err := fmt.Sscan(sh(t, pod, "cat /memory/count"), &n)
	require.NoError(t, err)
	return n
}

// requireMemory requires that the VM is the one that had the boot identifier and had counted to n, and
// that its program goes on.
func requireMemory(t *testing.T, pod, boot string, n int) {
	t.Helper()
	assert.Equal(t, boot, bootID(t, pod), "the VM was not booted again")
	now := count(t, pod)
	assert.GreaterOrEqual(t, now, n)
	eventually(t, "the program goes on", func() error {
		if next := count(t, pod); next <= now {
			return fmt.Errorf("it counted to %d, and before to %d", next, now)
		}
		return nil
	})
}

// eventsOf are the type, reason and message of each Event on the object of uid.
func eventsOf(t *testing.T, uid string) string {
	t.Helper()
	return must(t, "kubectl", "get", "events", "--field-selector", "involvedObject.uid="+uid, "-o", `jsonpath={range .items[*]}{.type} {.reason}: {.message}{"\n"}{end}`)
}

// entries are what lies in the claim's own filesystem.
func (v *volume) entries(t *testing.T) []string {
	t.Helper()
	found, err := filepath.Glob(v.path + "/.[a-z]*")
	require.NoError(t, err)
	return found
}

// nodeAddress is the node's InternalIP.
func nodeAddress(t *testing.T, node string) string {
	t.Helper()
	return strings.TrimSpace(must(t, "kubectl", "get", "node", node, "-o", `jsonpath={.status.addresses[?(@.type=="InternalIP")].address}`))
}

// serveNodeAPI makes what the node API needs of an operator: its serving pair for the address, and the
// right to call it, which the ServiceAccount default gets. It answers the certificate in PEM.
func serveNodeAPI(t *testing.T, address string) string {
	t.Helper()
	dir := t.TempDir()
	key, certificate := filepath.Join(dir, "tls.key"), filepath.Join(dir, "tls.crt")
	must(t, "openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes", "-days", "2",
		"-subj", "/CN=node-api", "-addext", "subjectAltName=IP:"+address, "-keyout", key, "-out", certificate)
	must(t, "kubectl", "-n", "mica-system", "create", "secret", "tls", "node-api", "--cert="+certificate, "--key="+key)
	must(t, "kubectl", "create", "rolebinding", "node-api", "--clusterrole=sandbox-node-api", "--serviceaccount=default:default")
	pem, err := os.ReadFile(certificate)
	require.NoError(t, err)
	return string(pem)
}
