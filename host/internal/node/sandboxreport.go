package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/release"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// AnnotationNodeEndpoint is the Sandbox annotation that holds the address of
// the node API serving the Sandbox's VM (ADR 0118 item 4).
const AnnotationNodeEndpoint = "sandbox.garam.sh/node-endpoint"

// ConditionGuestReady is the Sandbox condition that reports the VM's Guest
// Agent and its probes (ADR 0118 item 2, ADR 0057).
const ConditionGuestReady = "sandbox.garam.sh/GuestReady"

// The reasons ConditionGuestReady is given.
const (
	ReasonGuestReady            = "GuestReady"
	ReasonGuestAgentNotAnswered = "GuestAgentNotAnswered"
	ReasonProbePending          = "ProbePending"
	ReasonProbeFailing          = "ProbeFailing"
	ReasonVMNotRunning          = "VMNotRunning"
	ReasonVMGone                = "VMGone"
)

// ReasonVMMVersionDiffers is the reason of release.ConditionVMMReplaced.
const ReasonVMMVersionDiffers = "VMMVersionDiffers"

// SandboxObject is what the node agent reads of a Sandbox.
type SandboxObject struct {
	UID             string
	ResourceVersion string
	Labels          map[string]string
	Annotations     map[string]string
	Conditions      []metav1.Condition
	// OperatingMode is spec.operatingMode, and Deleting says the Sandbox has
	// a deletion timestamp.
	OperatingMode string
	Deleting      bool
	// NodeSelectorTerms are the required node affinity terms of the Sandbox's
	// podTemplate, which its next Pod is scheduled by.
	NodeSelectorTerms []corev1.NodeSelectorTerm
	// TemplateDigest is the suspendpin.TemplateDigest of the podTemplate's
	// spec.
	TemplateDigest string
}

// SandboxReader reads a Sandbox from the cluster's API server as the node agent's own
// ServiceAccount; a Sandbox it does not hold is ErrSandboxNotFound.
type SandboxReader interface {
	Sandbox(ctx context.Context, ref nodeapi.Sandbox) (SandboxObject, error)
}

// ErrSandboxNotFound is a Sandbox the API server does not hold, such as the
// Sandbox of a Pod no Sandbox owns.
var ErrSandboxNotFound = errors.New("sandbox not found")

// ErrSandboxConflict is a write made against a resource version that is no
// longer the Sandbox's.
var ErrSandboxConflict = errors.New("sandbox changed since it was read")

// SandboxWriter reads a Sandbox (agents.x-k8s.io) and writes the node
// agent's annotation and condition on it, as the node agent's own
// ServiceAccount. Each write is made against the resource version read and
// answers the new one; one against an older version is ErrSandboxConflict,
// so a write never undoes another's.
type SandboxWriter interface {
	SandboxReader
	// SetAnnotation sets key to value, or removes it when value is nil.
	SetAnnotation(ctx context.Context, ref nodeapi.Sandbox, resourceVersion, key string, value *string) (string, error)
	// SetConditions replaces the status's conditions with conditions.
	SetConditions(ctx context.Context, ref nodeapi.Sandbox, resourceVersion string, conditions []metav1.Condition) (string, error)
}

// DefaultReportInterval is how often the Reporter looks at the node's VMs.
const DefaultReportInterval = 5 * time.Second

// reportResync is how long a report the Sandbox already holds is trusted
// before it is read and written again, in case another writer dropped it.
const reportResync = 5 * time.Minute

// Reporter writes, on the Sandbox of each Pod whose VM the node runs, the
// node API's endpoint in AnnotationNodeEndpoint, the VM's guest health in
// ConditionGuestReady, while the VM sleeps ConditionSleep and, while the node
// would not restore a snapshot of it, release.ConditionVMMReplaced, and takes
// them off a Sandbox whose Pod has left the node unless another node's
// endpoint is there.
type Reporter struct {
	shim      *Shim
	sandboxes SandboxWriter
	endpoint  string
	interval  time.Duration
	log       *slog.Logger
	now       func() time.Time

	// works are the writes and withdrawals of each Sandbox's report.
	works apart[nodeapi.Sandbox]
	// seeded says written was first filled from the records' Reported.
	seeded bool

	mu sync.Mutex
	// written holds, per Sandbox, what was last written on it and when, the
	// zero report where that is not known; mu guards it.
	written map[nodeapi.Sandbox]report
}

// report is what the Reporter writes on one Sandbox; asleep is nil for a VM
// that does not sleep. keepGuest leaves ConditionGuestReady as the Sandbox
// holds it, for a VM on the node's disk, whose guest is what it was when it
// was snapshotted and answers nothing until it wakes.
type report struct {
	endpoint  string
	status    metav1.ConditionStatus
	reason    string
	message   string
	keepGuest bool
	asleep    *sleepCause
	// vmmReplaced is ConditionVMMReplaced's message, empty for none.
	vmmReplaced string
	at          time.Time
}

func (r report) same(o report) bool {
	return r.endpoint == o.endpoint && r.status == o.status && r.reason == o.reason && r.message == o.message && r.keepGuest == o.keepGuest && r.vmmReplaced == o.vmmReplaced &&
		(r.asleep == nil) == (o.asleep == nil) && (r.asleep == nil || *r.asleep == *o.asleep)
}

// NewReporter answers a Reporter over shim's VMs. endpoint is the node API's
// address, such as https://10.0.0.5:7443; empty writes no annotation, for a
// node that serves no node API. interval zero is DefaultReportInterval.
func NewReporter(shim *Shim, sandboxes SandboxWriter, endpoint string, interval time.Duration, log *slog.Logger) *Reporter {
	if interval == 0 {
		interval = DefaultReportInterval
	}
	return &Reporter{shim: shim, sandboxes: sandboxes, endpoint: endpoint, interval: interval, log: log, now: time.Now, written: map[nodeapi.Sandbox]report{}}
}

// Run reports every interval until ctx ends, then waits for the reports it
// started.
func (r *Reporter) Run(ctx context.Context) {
	defer r.works.wait()
	tick := time.NewTicker(r.interval)
	defer tick.Stop()
	for {
		r.look(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// heldVM is a Pod's VM as the records hold it, with the Pod's uid: key is
// its container's id, and disk and memory are copies of its records'.
type heldVM struct {
	runtime   v1alpha2.RuntimeServiceClient
	key       string
	machineID string
	podUID    string
	netns     string
	stopped   bool
	disk      *diskSleep
	memory    *podMemory
	stale     []snapshotRef
	layers    []string
	boots     int
	// main is the Kubernetes name of the Pod's main container, layout its
	// containers, and running the name in the Machine of each that runs, by
	// Kubernetes name.
	main    string
	layout  *podLayout
	running map[string]string
}

// vm answers the VM a call acts on, kept in s's records.
func (h heldVM) vm(s *Shim) *vm {
	return &vm{runtime: h.runtime, key: h.key, machineID: h.machineID, sleep: s.sleep, shim: s}
}

// vmLocked answers the VM of a sandbox, kept in s's records. The caller
// holds s.mu.
func (s *Shim) vmLocked(c *container) *vm {
	return &vm{runtime: s.runtimes[c.Handler], key: c.ID, machineID: c.MachineID, sleep: s.sleep, shim: s}
}

// heldVMs answers the VM of each Pod the node holds, by its Sandbox.
func (s *Shim) heldVMs() map[nodeapi.Sandbox]heldVM {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := map[nodeapi.Sandbox]heldVM{}
	for _, c := range s.recs.Containers {
		if c.Kind != kindSandbox || c.Pod.Namespace == "" || c.Pod.Name == "" {
			continue
		}
		vmc := c
		if vmc.MachineID == "" {
			continue
		}
		h := heldVM{
			runtime: s.runtimes[vmc.Handler], key: vmc.ID, machineID: vmc.MachineID, podUID: c.Pod.UID, netns: vmc.NetNS, stopped: vmc.Proc.Status == statusStopped,
			stale: slices.Clone(vmc.StaleSnapshots), layers: slices.Clone(vmc.PluginLayers), boots: vmc.boots,
		}
		h.main, h.layout, h.running = s.mainLocked(vmc), vmc.Layout, map[string]string{}
		for _, k := range s.recs.containersOf(vmc.ID) {
			if k.Proc.Status == statusRunning {
				h.running[k.KubernetesName] = k.Name
			}
		}
		if vmc.Disk != nil {
			d := *vmc.Disk
			h.disk = &d
		}
		if vmc.Memory != nil {
			m := *vmc.Memory
			h.memory = &m
		}
		held[nodeapi.Sandbox{Namespace: c.Pod.Namespace, Name: c.Pod.Name}] = h
	}
	return held
}

// look starts the report of each of the node's VMs, and the withdrawal of each
// that left. The first look also takes in the Sandboxes the records say were
// reported on, as written long ago: one still held is written again and one no
// longer held is withdrawn.
func (r *Reporter) look(ctx context.Context) {
	r.mu.Lock()
	if !r.seeded {
		for _, sandbox := range r.shim.reported() {
			if _, ok := r.written[sandbox]; !ok {
				r.written[sandbox] = report{}
			}
		}
		r.seeded = true
	}
	written := slices.SortedFunc(maps.Keys(r.written), compareSandbox)
	r.mu.Unlock()
	held := r.shim.heldVMs()
	for _, sandbox := range slices.SortedFunc(maps.Keys(held), compareSandbox) {
		r.works.start(sandbox, func() { r.reportOn(ctx, sandbox, held[sandbox]) })
	}
	for _, sandbox := range written {
		if _, still := held[sandbox]; !still {
			r.works.start(sandbox, func() { r.takeOff(ctx, sandbox) })
		}
	}
}

// reportOn writes what the VM h calls for on its Sandbox, unless the Sandbox holds
// it already.
func (r *Reporter) reportOn(ctx context.Context, sandbox nodeapi.Sandbox, h heldVM) {
	want, ok := r.wanted(ctx, h)
	if !ok {
		return
	}
	r.mu.Lock()
	last, done := r.written[sandbox]
	r.mu.Unlock()
	if done && last.same(want) && r.now().Sub(last.at) < reportResync {
		return
	}
	if err := r.write(ctx, sandbox, want); err != nil {
		r.distrust(sandbox)
		r.log.Warn("report on the Sandbox", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
		return
	}
	want.at = r.now()
	r.mu.Lock()
	r.written[sandbox] = want
	r.mu.Unlock()
	r.shim.setReported(sandbox, true)
}

// takeOff withdraws the report of a Sandbox whose Pod left the node.
func (r *Reporter) takeOff(ctx context.Context, sandbox nodeapi.Sandbox) {
	if err := r.withdraw(ctx, sandbox); err != nil {
		r.distrust(sandbox)
		r.log.Warn("withdraw the report on the Sandbox", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
		return
	}
	r.mu.Lock()
	delete(r.written, sandbox)
	r.mu.Unlock()
	r.shim.setReported(sandbox, false)
}

// distrust makes the next look write or withdraw the report of sandbox, whose
// annotation and conditions a write that failed may have left halfway.
func (r *Reporter) distrust(sandbox nodeapi.Sandbox) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.written[sandbox] = report{}
}

// reported answers the Sandboxes the records say were reported on.
func (s *Shim) reported() []nodeapi.Sandbox {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.recs.Reported)
}

// setReported records sandbox as reported on, or no longer, saving the
// records when that changes them.
func (s *Shim) setReported(sandbox nodeapi.Sandbox, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.Contains(s.recs.Reported, sandbox) == on {
		return
	}
	if on {
		s.recs.Reported = append(s.recs.Reported, sandbox)
	} else {
		s.recs.Reported = slices.DeleteFunc(s.recs.Reported, func(o nodeapi.Sandbox) bool { return o == sandbox })
	}
	if err := s.save(); err != nil {
		s.log.Warn("save records", "error", err)
	}
}

func compareSandbox(a, b nodeapi.Sandbox) int {
	return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
}

// wanted answers the report a VM calls for; false when micad could not be
// asked, so the last report stands.
func (r *Reporter) wanted(ctx context.Context, h heldVM) (report, bool) {
	want := report{endpoint: r.endpoint}
	if h.stopped {
		want.status, want.reason, want.message = metav1.ConditionFalse, ReasonVMNotRunning, "the VM is stopped"
		return want, true
	}
	if h.disk != nil {
		want.keepGuest = true
		want.asleep = &sleepCause{since: h.disk.Since, cause: h.disk.Cause, reason: ReasonNodeSnapshot}
		return want, true
	}
	m, err := h.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: h.machineID})
	switch {
	case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
		want.status, want.reason, want.message = metav1.ConditionFalse, ReasonVMGone, "the node's runtime holds no VM for the Pod"
		return want, true
	case err != nil:
		return report{}, false
	}
	want.status, want.reason, want.message = guestReady(m.GetMachine())
	want.vmmReplaced = vmmReplaced(m.GetMachine())
	if m.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_PAUSED {
		asleep := r.shim.sleep.paused(h.key, causeUnknown)
		want.asleep = &asleep
	} else {
		r.shim.sleep.notAsleep(h.key)
	}
	return want, true
}

// guestReady answers ConditionGuestReady for a Machine: true when it runs or
// sleeps in memory, its Guest Agent answered at its last start and every
// probe it was given passes.
func guestReady(m *v1alpha2.Machine) (metav1.ConditionStatus, string, string) {
	switch m.GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING, v1alpha2.MachineState_MACHINE_STATE_PAUSED:
	default:
		return metav1.ConditionFalse, ReasonVMNotRunning, "the VM is " + strings.ToLower(strings.TrimPrefix(m.GetState().String(), "MACHINE_STATE_"))
	}
	if m.GetGuestAgent() == nil {
		return metav1.ConditionUnknown, ReasonGuestAgentNotAnswered, "the VM's Guest Agent has not answered since the VM started"
	}
	var failing, pending []string
	for _, p := range m.GetProbes() {
		switch p.GetStatus() {
		case v1alpha2.ProbeStatus_PROBE_STATUS_PASSING:
		case v1alpha2.ProbeStatus_PROBE_STATUS_FAILING:
			failing = append(failing, fmt.Sprintf("%s (%s)", p.GetName(), p.GetLastFailure()))
		default:
			pending = append(pending, p.GetName())
		}
	}
	switch {
	case len(failing) > 0:
		return metav1.ConditionFalse, ReasonProbeFailing, "failing: " + strings.Join(failing, ", ")
	case len(pending) > 0:
		return metav1.ConditionUnknown, ReasonProbePending, "no result yet: " + strings.Join(pending, ", ")
	}
	return metav1.ConditionTrue, ReasonGuestReady, fmt.Sprintf("the Guest Agent %s answered and %d probes pass", m.GetGuestAgent().GetVersion(), len(m.GetProbes()))
}

// write puts want on the Sandbox: the endpoint when the node serves the node
// API, ConditionGuestReady unless want keeps it, keeping its transition time
// while its status stands, and ConditionSleep while the VM sleeps, its
// transition time when it fell asleep. A Sandbox the API server does not hold
// is left alone.
func (r *Reporter) write(ctx context.Context, sandbox nodeapi.Sandbox, want report) error {
	obj, err := r.sandboxes.Sandbox(ctx, sandbox)
	if errors.Is(err, ErrSandboxNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	rv := obj.ResourceVersion
	if want.endpoint != "" && obj.Annotations[AnnotationNodeEndpoint] != want.endpoint {
		if rv, err = r.sandboxes.SetAnnotation(ctx, sandbox, rv, AnnotationNodeEndpoint, &want.endpoint); err != nil {
			return fmt.Errorf("set %s: %w", AnnotationNodeEndpoint, err)
		}
	}
	conditions := slices.Clone(obj.Conditions)
	changed := !want.keepGuest && meta.SetStatusCondition(&conditions, metav1.Condition{
		Type: ConditionGuestReady, Status: want.status, Reason: want.reason, Message: want.message,
		LastTransitionTime: metav1.NewTime(r.now()),
	})
	if setSleep(&conditions, want.asleep) {
		changed = true
	}
	if want.vmmReplaced == "" {
		changed = meta.RemoveStatusCondition(&conditions, release.ConditionVMMReplaced) || changed
	} else {
		changed = meta.SetStatusCondition(&conditions, metav1.Condition{
			Type: release.ConditionVMMReplaced, Status: metav1.ConditionTrue, Reason: ReasonVMMVersionDiffers, Message: want.vmmReplaced,
			LastTransitionTime: metav1.NewTime(r.now()),
		}) || changed
	}
	if !changed {
		return nil
	}
	if _, err := r.sandboxes.SetConditions(ctx, sandbox, rv, conditions); err != nil {
		return fmt.Errorf("set %s, %s and %s: %w", ConditionGuestReady, ConditionSleep, release.ConditionVMMReplaced, err)
	}
	return nil
}

// setSleep makes conditions carry ConditionSleep as asleep states it, none
// when it is nil, and answers whether they changed.
func setSleep(conditions *[]metav1.Condition, asleep *sleepCause) bool {
	cur := meta.FindStatusCondition(*conditions, ConditionSleep)
	if asleep == nil {
		return meta.RemoveStatusCondition(conditions, ConditionSleep)
	}
	reason := asleep.reason
	if reason == "" {
		reason = ReasonPaused
	}
	want := metav1.Condition{
		Type: ConditionSleep, Status: metav1.ConditionTrue, Reason: reason, Message: asleep.cause,
		LastTransitionTime: metav1.NewTime(asleep.since),
	}
	if cur != nil && cur.Status == want.Status && cur.Reason == want.Reason && cur.Message == want.Message && cur.LastTransitionTime.Equal(&want.LastTransitionTime) {
		return false
	}
	// A VM that woke and fell asleep again between two reports has a new
	// transition time, which SetStatusCondition keeps while the status stands.
	meta.RemoveStatusCondition(conditions, ConditionSleep)
	meta.SetStatusCondition(conditions, want)
	return true
}

// withdraw takes the endpoint and the conditions off the Sandbox of a Pod
// that left the node, unless another node's endpoint is on it, which the
// conditions are then that node's.
func (r *Reporter) withdraw(ctx context.Context, sandbox nodeapi.Sandbox) error {
	obj, err := r.sandboxes.Sandbox(ctx, sandbox)
	if errors.Is(err, ErrSandboxNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	endpoint, annotated := obj.Annotations[AnnotationNodeEndpoint]
	if annotated && endpoint != r.endpoint {
		return nil
	}
	rv := obj.ResourceVersion
	if annotated {
		if rv, err = r.sandboxes.SetAnnotation(ctx, sandbox, rv, AnnotationNodeEndpoint, nil); err != nil {
			return fmt.Errorf("remove %s: %w", AnnotationNodeEndpoint, err)
		}
	}
	conditions := slices.Clone(obj.Conditions)
	removedGuest := meta.RemoveStatusCondition(&conditions, ConditionGuestReady)
	removedSleep := meta.RemoveStatusCondition(&conditions, ConditionSleep)
	removedVMM := meta.RemoveStatusCondition(&conditions, release.ConditionVMMReplaced)
	if !removedGuest && !removedSleep && !removedVMM {
		return nil
	}
	if _, err := r.sandboxes.SetConditions(ctx, sandbox, rv, conditions); err != nil {
		return fmt.Errorf("remove %s, %s and %s: %w", ConditionGuestReady, ConditionSleep, release.ConditionVMMReplaced, err)
	}
	return nil
}
