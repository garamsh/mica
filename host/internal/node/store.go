// Package node is the node agent's core: the shim API server that keeps one
// VM per Pod on the node's micad (ADR 0126, ADR 0155) and the node API's calls
// on those VMs (ADR 0125). The records it keeps outlive the node agent's
// process, and the VMs outlive it too: micad holds them, not the node agent.
package node

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/atomicfile"
	"github.com/garamsh/mica/lib/nodeapi"
)

// kind is what a held container is in its Pod.
type kind string

const (
	kindSandbox   kind = "sandbox"
	kindContainer kind = "container"
)

// procStatus is a held process's status, the shim API's values by name.
type procStatus string

const (
	statusCreated procStatus = "created"
	statusRunning procStatus = "running"
	statusStopped procStatus = "stopped"
)

// stdio is the host paths containerd made for a process's streams.
type stdio struct {
	Stdin    string `json:"stdin,omitempty"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	Terminal bool   `json:"terminal,omitempty"`
}

// exit is how a process ended.
type exit struct {
	Status   uint32    `json:"status"`
	ExitedAt time.Time `json:"exitedAt"`
	// WithVM says a container ended because its VM did and no call asked for
	// it, so the VM's next start may run it again on what it wrote (RA-196).
	WithVM bool `json:"withVM,omitempty"`
}

// process is a held process: a container's own or an exec of it.
type process struct {
	PID    uint32     `json:"pid"`
	Status procStatus `json:"status"`
	Stdio  stdio      `json:"stdio"`
	Exit   *exit      `json:"exit,omitempty"`
	// Process is an exec's OCI process object, JSON; empty for a container's
	// own process.
	Process json.RawMessage `json:"process,omitempty"`
	// RuntimeExecID is the exec id the process runs under on micad, set once
	// it started.
	RuntimeExecID string `json:"runtimeExecId,omitempty"`
	// Relayed is how many output bytes were written to the stdio paths, so a
	// relay started again after a restart writes none twice.
	Relayed uint64 `json:"relayed,omitempty"`
	// Missing is how many bytes of an exec's output, of those Relayed counts, no
	// path got though a reader follows them, so the exec does not end as a
	// success.
	Missing uint64 `json:"missing,omitempty"`
	// Notices are what an exec's reader is told at its end of what a node agent's
	// end may have done to its streams. An exec with one does not end as a
	// success.
	Notices []string `json:"notices,omitempty"`
	// InputWritten is how many input bytes were sent to micad.
	InputWritten uint64 `json:"inputWritten,omitempty"`
	// InputRest is input read from the stdin path after InputWritten that the
	// command had not taken when the node agent stopped.
	InputRest []byte `json:"inputRest,omitempty"`
	// InputAwaited says no writer had opened the stdin path when the node
	// agent stopped.
	InputAwaited bool `json:"inputAwaited,omitempty"`
	// InputEnded says the input's end was read from the stdin path, and
	// InputClosed that nothing of it is left to relay.
	InputEnded  bool `json:"inputEnded,omitempty"`
	InputClosed bool `json:"inputClosed,omitempty"`
	// Signalled is the last signal Kill delivered to a container's VM, so a
	// VM seen stopped after it is answered as that signal ended it.
	Signalled uint32 `json:"signalled,omitempty"`
}

// pod is what a sandbox's spec says of its Pod, from the CRI annotations.
type pod struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	UID       string `json:"uid,omitempty"`
}

// container is a held sandbox or container and its processes. A sandbox is
// the Pod's one VM: it holds the Machine, which is named by its id, and its
// disk sleep, snapshots and plugin layers. A container is one of the Pod's
// containers, which the Machine runs.
type container struct {
	ID         string              `json:"id"`
	Kind       kind                `json:"kind"`
	SandboxID  string              `json:"sandboxId"`
	Handler    string              `json:"handler"`
	Bundle     string              `json:"bundle"`
	CgroupPath string              `json:"cgroupPath,omitempty"`
	Pod        pod                 `json:"pod,omitzero"`
	MachineID  string              `json:"machineId,omitempty"`
	Proc       *process            `json:"process"`
	Execs      map[string]*process `json:"execs,omitempty"`
	// NetNS is the path on the host of a sandbox's network namespace, the
	// Pod's, where the CRI plugin's port-forward dials; empty when its spec
	// joins none.
	NetNS string `json:"netns,omitempty"`
	// Layout is the Pod's containers and main container, read from its spec
	// at the sandbox's create; nil when the node agent reads no Pod.
	Layout *podLayout `json:"layout,omitempty"`
	// Name is a container's name in the Machine, which is its id unless it
	// adopted a container the restored Machine already ran; KubernetesName
	// is its name in the Pod, ImageDigest its image's, and Run the request
	// that created it as protojson, which marks a container the VM's restart starts again.
	Name           string          `json:"name,omitempty"`
	KubernetesName string          `json:"kubernetesName,omitempty"`
	ImageDigest    string          `json:"imageDigest,omitempty"`
	Run            json.RawMessage `json:"run,omitempty"`
	// Swept says the containers the restored Machine ran and no container of
	// the Pod took were stopped and deleted.
	Swept bool `json:"swept,omitempty"`
	// Stopping says a Kill of one of the sandbox's containers began the end of
	// its Pod, so a snapshot taken then is the VM's last state.
	Stopping bool `json:"stopping,omitempty"`
	// Disk is set while the sandbox's VM sleeps on the node's disk.
	Disk *diskSleep `json:"diskSleep,omitempty"`
	// Restores counts the restores asked for the VM, which name each
	// restored Machine and its snapshots.
	Restores int `json:"restores,omitempty"`
	// Memory is set while the Pod's memory request is not what its spec
	// asked for at the create, or a change of it is being asked.
	Memory *podMemory `json:"podMemory,omitempty"`
	// StaleSnapshots are snapshots of the VM no longer needed and not yet
	// deleted on micad.
	StaleSnapshots []snapshotRef `json:"staleSnapshots,omitempty"`
	// PluginLayers are the plugin layers the VM had attached when the node
	// agent last saw it run, so their blobs stay in the cache while it is
	// stopped or asleep, across a restart of the node agent too.
	PluginLayers []string `json:"pluginLayers,omitempty"`
	// FromSnapshot is the SandboxSnapshot's snapshot the VM is restored
	// from at its start instead of booted (ADR 0169 item 5). The snapshot
	// is the SandboxSnapshot's, never deleted with the container.
	FromSnapshot *snapshotRef `json:"fromSnapshot,omitempty"`
	// FromSuspend says FromSnapshot is the Sandbox's suspend snapshot.
	FromSuspend bool `json:"fromSuspend,omitempty"`
	// FromTemplate is the template snapshot the VM is restored from at its
	// start, or put to sleep on the node's disk as when it is a warm pool's
	// (ADR 0172). The snapshot is the node's, never deleted with the
	// container.
	FromTemplate *templateStart `json:"fromTemplate,omitempty"`
	// Claims are the Pod's claims the VM has disks in.
	Claims []heldClaim `json:"claims,omitempty"`
	// Declared is what the sandbox's Pod declared when its VM was made or
	// restored.
	Declared *declaration `json:"declared,omitempty"`
	// Suspended says the VM, which has claims, was ended with its suspend
	// snapshot kept: no Machine runs, and the Pod's processes end at their Kill.
	Suspended bool `json:"suspended,omitempty"`
	// Held says that the VM sleeps until ResumeVM, whatever calls come for it.
	Held bool `json:"held,omitempty"`
	// boots counts the times StartAgain booted the VM, whose guest has merged
	// no plugin since.
	boots int
	// takenUp says an earlier node agent left it created, so a start of it may
	// have been asked and not recorded.
	takenUp bool
}

// templateStart is how a container's VM starts from its template's snapshot.
type templateStart struct {
	Key      string      `json:"key"`
	Snapshot snapshotRef `json:"snapshot"`
	// Hostname is the new identity's hostname, from the Pod's name.
	Hostname string `json:"hostname"`
	// MemoryBytes is the template VM's memory.
	MemoryBytes uint64 `json:"memoryBytes"`
	// Pooled says the Sandbox was a warm pool's at the create, so its VM
	// waits on the node's disk until the Sandbox is claimed or used.
	Pooled bool `json:"pooled,omitempty"`
	// Env is the digest of each container's environment the template's VM
	// runs with, by Kubernetes name, which a container made in the restored
	// VM must have the same of.
	Env map[string]string `json:"env,omitempty"`
	// Template is the Sandbox's SandboxTemplate, as namespace/name, and
	// Combination the plugins the snapshot bakes, empty for the template's own
	// snapshot; the restore's log line names both.
	Template    string `json:"template,omitempty"`
	Combination string `json:"combination,omitempty"`
}

// templateSnapshot is a template snapshot the node holds (ADR 0172).
type templateSnapshot struct {
	// Template is the SandboxTemplate, as namespace/name.
	Template string      `json:"template"`
	Handler  string      `json:"handler"`
	Snapshot snapshotRef `json:"snapshot"`
	// MemoryBytes is the template VM's memory.
	MemoryBytes uint64 `json:"memoryBytes"`
	// Superseded says a newer snapshot of the template was made, so this one
	// is deleted once no container's VM is to be restored from it.
	Superseded bool `json:"superseded,omitempty"`
	// Generation is the SandboxTemplate's metadata.generation the snapshot
	// was made at; zero in a record written before it was kept.
	Generation int64 `json:"generation,omitempty"`
	// Combination names the plugins baked into it, empty for none, which a
	// newer snapshot of the template supersedes it only for (ADR 0184).
	Combination string `json:"combination,omitempty"`
	// Plugins are the plugins baked into it in the slots they hold, whose
	// blobs the plugin cache keeps and whose layers its restore attaches.
	Plugins []templatePlugin `json:"plugins,omitempty"`
	// Env is the digest of each container's environment, as the kubelet
	// resolved it for the Pod the template was made from, by Kubernetes name.
	Env map[string]string `json:"env,omitempty"`
	// SizeBytes is the snapshot's size as its handler's micad lists it, which
	// the disk budget counts; zero in a record written before it was kept.
	SizeBytes uint64 `json:"sizeBytes,omitempty"`
	// LastUsed is when a container last started from it.
	LastUsed time.Time `json:"lastUsed,omitzero"`
	// Made names what its key took from the node agent and its handler
	// (templatesMadeBy), which no key takes once either changed; empty in a
	// record written before it was kept.
	Made string `json:"made,omitempty"`
}

// templatePlugin is a plugin baked into a template snapshot: its name, its
// ref by digest, every blob of it, and its layers in the slots they hold.
type templatePlugin struct {
	Name   string   `json:"name"`
	Ref    string   `json:"ref"`
	Blobs  []string `json:"blobs"`
	Layers []string `json:"layers"`
}

// snapshotRef names a snapshot on micad by its identifier and digest.
type snapshotRef struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
}

// diskSleep is a container's VM asleep on the node's disk (ADR 0118 item 2,
// ADR 0167): a snapshot of its Machine, whose VMM is ended.
type diskSleep struct {
	Snapshot snapshotRef `json:"snapshot"`
	// Since is when the VM went to sleep, in memory or on the disk, and
	// Cause what put it there.
	Since time.Time `json:"since"`
	Cause string    `json:"cause"`
	// MemoryBytes is the VM's memory, which its restore takes from the
	// node's wake reserve.
	MemoryBytes uint64 `json:"memoryBytes"`
	// Template says the snapshot is a template snapshot the node shares, never
	// deleted with the container, and Hostname the new identity its restore
	// gives (ADR 0172).
	Template bool   `json:"template,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	// NetworkPolicy is the Machine's policy as protojson, which the restore
	// applies to the restored Machine.
	NetworkPolicy json.RawMessage `json:"networkPolicy,omitempty"`
	// Ended says the snapshotted Machine is stopped and deleted; until it
	// is, a wake resumes that Machine instead of restoring.
	Ended bool `json:"ended,omitempty"`
	// Restoring is the Machine a restore was asked to make and that the
	// records do not hold yet, so a wake after a restart adopts it.
	Restoring string `json:"restoring,omitempty"`
}

// podMemory is the node agent's change to the memory request of a Pod's
// containers by in-place resize (ADR 0167 items 3 to 5).
type podMemory struct {
	// Requests are the memory requests the shrink changes, by container,
	// as they were before it, which a wake grows them back to.
	Requests map[string]string `json:"requests"`
	// Shrunk says the API server took the shrink.
	Shrunk bool `json:"shrunk,omitempty"`
	// Refused is why the request is left as it is: the API server refused
	// the shrink, or the Pod's spec does not allow one; or, Shrunk, why the
	// grow is not asked again until the VM's next wake: the API server
	// refused it.
	Refused string `json:"refused,omitempty"`
	// Reserve is the memory the VM runs on from the node's wake reserve
	// since its restore, until the grow is in effect; zero when it runs on
	// none.
	Reserve uint64 `json:"reserve,omitempty"`
	// Covered says VMs moved to the disk freed memory for this one, so it
	// counts against the reserve no more.
	Covered bool `json:"covered,omitempty"`
	// Suspended says the grow was answered Infeasible and the Sandbox was
	// made Suspended, or found gone.
	Suspended bool `json:"suspended,omitempty"`
	// Grown says the API server took the grow: the Pod's spec requests
	// Request again, whether or not the kubelet holds it yet.
	Grown bool `json:"grown,omitempty"`
}

// records is everything the node agent keeps, as written to its state file.
type records struct {
	// Version is the file's format; a file of another is refused.
	Version int    `json:"version"`
	NextPID uint32 `json:"nextPid"`
	// Stopped says the node agent that wrote the file stopped its relays, so
	// every offset is what the paths took; one that was killed left it unset.
	Stopped    bool                  `json:"stopped,omitempty"`
	Containers map[string]*container `json:"containers"`
	// Templates are the template snapshots the node holds, by their key.
	Templates map[string]*templateSnapshot `json:"templates,omitempty"`
	// Suspended are the snapshots of the VMs of Suspended Sandboxes, by the
	// Sandbox's namespace and name, which hold them until a Pod is restored
	// from them or the Sandbox no longer names them (ADR 0187).
	Suspended map[string]*suspendSnapshot `json:"suspended,omitempty"`
	// SuspendFailures are the failed suspends of a Sandbox's VM, by the
	// Sandbox's namespace and name, which bound how long its Pod is kept
	// from ending (ADR 0202).
	SuspendFailures map[string]*suspendFailures `json:"suspendFailures,omitempty"`
	// ColdBoots are the Sandboxes a suspend gave up on since their memory was
	// last kept, by the same key, each with the Sandbox's uid: their Pods are
	// not restored from a SandboxSnapshot, which is older than what was lost.
	ColdBoots map[string]string `json:"coldBoots,omitempty"`
	// CallExecs are the node API's commands not known to have ended, by their
	// exec id on micad.
	CallExecs map[string]callExec `json:"callExecs,omitempty"`
	// Reported are the Sandboxes the Reporter wrote its report on and has
	// not taken it off, so a restarted node agent takes it off one whose
	// Pod left the node meanwhile.
	Reported []nodeapi.Sandbox `json:"reported,omitempty"`
	// ShimRelease is the release the last shim to call Info stated, so a
	// restarted node agent still knows the shim of the Pods it holds, which
	// do not call Info again (ADR 0201).
	ShimRelease string `json:"shimRelease,omitempty"`
}

// suspendSnapshot is the snapshot a Suspended Sandbox's VM was written to
// before its Pod ended.
type suspendSnapshot struct {
	Handler     string      `json:"handler"`
	Snapshot    snapshotRef `json:"snapshot"`
	ImageDigest string      `json:"imageDigest,omitempty"`
	// Images are the image digests of the Pod's containers when it was taken,
	// by their Kubernetes names, which the next Pod's must match.
	Images map[string]string `json:"images,omitempty"`
	// Claims are the claims the VM had, which the next Pod's must match.
	Claims []heldClaim `json:"claims,omitempty"`
	// Declared is what the Pod of the VM declared, which the next Pod's must
	// match; nil in a record written before, which is restored unchecked.
	Declared *declaration `json:"declared,omitempty"`
	// SandboxUID is the uid of the Sandbox it was taken for, and ContainerID
	// the sandbox, the Pod's VM, it was taken of.
	SandboxUID  string `json:"sandboxUid,omitempty"`
	ContainerID string `json:"containerId,omitempty"`
	// TakenAt is when it was taken; Annotated says the Sandbox names it and is
	// pinned to the node, and Restored that a Pod's VM was restored from it.
	// A record is written before the snapshot is taken, its digest empty
	// until micad answers it, so a snapshot cut short by a restart is found.
	TakenAt   time.Time `json:"takenAt"`
	Annotated bool      `json:"annotated,omitempty"`
	Restored  bool      `json:"restored,omitempty"`
	// RestoredTo is the sandbox, the Pod's VM, last restored from it.
	RestoredTo string `json:"restoredTo,omitempty"`
	// Outdated says the VM it was taken of runs on, its suspend not having
	// finished, and it is yet to be taken off the Sandbox.
	Outdated bool `json:"outdated,omitempty"`
	// AnnotatedAt is when the suspend finished, which a pass keeps the
	// snapshot for a grace after (ADR 0202); zero in a record written before.
	AnnotatedAt time.Time `json:"annotatedAt,omitzero"`
	// OriginalTerms are the required node affinity terms of the Sandbox's
	// podTemplate before the pin, which taking the pin off puts back;
	// TermsKept says they were read, and the pin may have been written.
	OriginalTerms []corev1.NodeSelectorTerm `json:"originalTerms,omitempty"`
	TermsKept     bool                      `json:"termsKept,omitempty"`
}

// unfinished answers whether the suspend that took the snapshot did not
// finish, so that no Pod is restored from it: it was cut off, or its VM ran on.
func (r suspendSnapshot) unfinished() bool { return !r.Annotated || r.Outdated }

// suspendFailures counts the suspends of the VM ContainerID that failed, the
// first at Since; GaveUp says its Pod ends without its memory.
type suspendFailures struct {
	ContainerID string    `json:"containerId"`
	Attempts    int       `json:"attempts"`
	Since       time.Time `json:"since"`
	GaveUp      bool      `json:"gaveUp,omitempty"`
}

const recordsVersion = 2

// oneContainerRecordsVersion is the format of the node agent that ran a Pod's
// one container as its VM.
const oneContainerRecordsVersion = 1

// firstPID is the first pid the node agent gives. A VM's process has no pid
// on the host, so the pid answered is the node agent's own number for it.
const firstPID = 1 << 22

// loadRecords reads the state file at path, or answers empty records when
// there is none. A file of the one-container format (version 1) holds records
// a Pod's records cannot be made from, so it is renamed to
// <path>.v1-<now's date and time> and the records answered are empty, setAside
// naming where the file went; the VMs it named are ended by the node agent's
// reclaim once no record or Pod owns them. A file of a version newer than
// recordsVersion is refused.
func loadRecords(path string, now time.Time) (recs *records, setAside string, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return emptyRecords(), "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read records: %w", err)
	}
	var r records
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, "", fmt.Errorf("read records %s: %w", path, err)
	}
	switch {
	case r.Version == recordsVersion:
	case r.Version == oneContainerRecordsVersion:
		setAside = path + ".v1-" + now.UTC().Format("2006-01-02T150405Z")
		if err := os.Rename(path, setAside); err != nil {
			return nil, "", fmt.Errorf("read records %s: format version %d, not %d, and it cannot be set aside: %w", path, r.Version, recordsVersion, err)
		}
		return emptyRecords(), setAside, nil
	default:
		return nil, "", fmt.Errorf("read records %s: format version %d, not %d: the file was written by a newer node agent; run that release again, or stop mica-node, delete the state file and start it again", path, r.Version, recordsVersion)
	}
	if r.Containers == nil {
		r.Containers = map[string]*container{}
	}
	return &r, "", nil
}

func emptyRecords() *records {
	return &records{Version: recordsVersion, NextPID: firstPID, Containers: map[string]*container{}}
}

// save writes the records to path whole, replacing the file atomically.
func (r *records) save(path string) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encode records: %w", err)
	}
	if err := atomicfile.Write(path, raw, 0o600); err != nil {
		return fmt.Errorf("write records: %w", err)
	}
	return nil
}

func (r *records) newPID() uint32 {
	r.NextPID++
	return r.NextPID
}

// byPod answers the sandbox, which holds the VM, of the Pod namespace/name.
func (r *records) byPod(namespace, name string) *container {
	for _, c := range r.Containers {
		if c.Kind == kindSandbox && c.Pod.Namespace == namespace && c.Pod.Name == name {
			return c
		}
	}
	return nil
}

// containersOf answers the containers of the sandbox sandboxID by their ids.
func (r *records) containersOf(sandboxID string) []*container {
	var cs []*container
	for _, c := range r.Containers {
		if c.Kind == kindContainer && c.SandboxID == sandboxID {
			cs = append(cs, c)
		}
	}
	slices.SortFunc(cs, func(a, b *container) int { return cmp.Compare(a.Proc.PID, b.Proc.PID) })
	return cs
}

// containerNamed answers the container of sandbox sandboxID the Pod names
// name.
func (r *records) containerNamed(sandboxID, name string) *container {
	for _, c := range r.containersOf(sandboxID) {
		if c.KubernetesName == name {
			return c
		}
	}
	return nil
}
