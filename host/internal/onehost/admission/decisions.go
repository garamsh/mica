package admission

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node"
)

// The reasons several fields share.
const (
	onSandbox   = "the annotation belongs on the Sandbox"
	kept        = "mica-host writes this field itself"
	placed      = "one host places no Pod, so there is nothing to choose"
	noClaims    = "one host has no claims: use an emptyDir, which lives as long as the computer"
	noService   = "one host has no Service and no cluster's names"
	noSecrets   = "one host holds no Secret or ConfigMap: write a plain value, and give a secret to the egress gateway"
	noIdentity  = "one host has no service accounts"
	noNamespace = "a computer is a VM and shares no namespace with its host"
	noProbe     = "a VM that sleeps would fail the kubelet's probe: use the Pod annotation " + node.AnnotationProbes
	noNames     = "one host gives a computer its name in the network, and no resolver"
	noDevices   = "one host hands out no devices"
	noVolume    = "one host has no volume of this kind: use an emptyDir or an image volume"
	noProfile   = "a container is confined by its VM, and MICA applies no profile of this kind"
	noWindows   = "a computer runs Linux"
	noResize    = "one host does not resize a computer that runs"
	noHook      = "one host runs no lifecycle hooks"
	noMessage   = "one host reads no termination message"
	noPool      = "one host keeps no templates and no warm pools"
	noEgress    = "one host has no egress gateway yet, so a computer has no way out to a network"
)

// The paths of the two Pod levels in a Sandbox.
const (
	template = "spec.podTemplate"
	podSpec  = template + ".spec"
)

// decisions is what one host does with each field of a Sandbox, by the
// field's path with [] for every index.
var decisions = func() map[string]decision {
	d := map[string]decision{
		"apiVersion": {judge: only("one host takes "+v1beta1.GroupVersion.String(), v1beta1.GroupVersion.String())},
		"kind":       {judge: only("one host takes a Sandbox", "Sandbox")},

		"metadata":                 {parts: true},
		"metadata.name":            {},
		"metadata.namespace":       {},
		"metadata.uid":             {},
		"metadata.resourceVersion": {},
		"metadata.labels":          {},
		"metadata.annotations": {judge: annotations(map[string]func(string) error{
			node.AnnotationPlugins:          node.CheckPlugins,
			node.AnnotationRestartRequested: func(string) error { return nil },
		})},
		"metadata.creationTimestamp":          {},
		"metadata.deletionTimestamp":          {},
		"metadata.generateName":               {refused: "a Sandbox is put by its name"},
		"metadata.selfLink":                   {refused: kept},
		"metadata.generation":                 {refused: "one host counts no generations"},
		"metadata.deletionGracePeriodSeconds": {refused: kept},
		"metadata.ownerReferences":            {refused: "one host deletes an object only when it is asked to"},
		"metadata.finalizers":                 {refused: "one host deletes an object only when it is asked to"},
		"metadata.managedFields":              {refused: kept},

		"spec":                        {parts: true},
		"spec.volumeClaimTemplates":   {refused: noClaims},
		"spec.service":                {judge: only(noService, false)},
		"spec.shutdownTime":           {refused: "one host ends no computer by the clock"},
		"spec.shutdownPolicy":         {judge: only("one host ends no computer by the clock", v1beta1.ShutdownPolicyRetain)},
		"spec.operatingMode":          {judge: only("a computer is Running or Suspended", v1beta1.SandboxOperatingModeRunning, v1beta1.SandboxOperatingModeSuspended)},
		"status":                      {},
		template:                      {parts: true},
		template + ".metadata":        {parts: true},
		template + ".metadata.labels": {},
		template + ".metadata.annotations": {judge: annotations(map[string]func(string) error{
			node.AnnotationProbes: node.CheckProbes,
		})},
	}
	for name, decided := range podDecisions {
		d[podSpec+"."+name] = decided
	}
	d[podSpec] = decision{parts: true}
	for _, list := range []string{".containers", ".initContainers"} {
		d[podSpec+list] = decision{parts: true}
		for name, decided := range containerDecisions {
			d[podSpec+list+"[]."+name] = decided
		}
	}
	d[podSpec+".initContainers[].restartPolicy"] = decision{judge: only("an init container is started again only as a sidecar", corev1.ContainerRestartPolicyAlways)}
	return d
}()

// podDecisions are those of a Pod's spec but its containers.
var podDecisions = map[string]decision{
	"ephemeralContainers":           {refused: "a container is added with the computer, not to one that runs"},
	"restartPolicy":                 {},
	"terminationGracePeriodSeconds": {},
	"activeDeadlineSeconds":         {refused: "one host ends no computer by the clock"},
	"dnsPolicy":                     {refused: noNames},
	"dnsConfig":                     {refused: noNames},
	"hostname":                      {refused: noNames},
	"hostnameOverride":              {refused: noNames},
	"subdomain":                     {refused: noNames},
	"setHostnameAsFQDN":             {judge: only(noNames, false)},
	"hostAliases":                   {refused: noNames},
	"nodeSelector":                  {refused: placed},
	"nodeName":                      {refused: placed},
	"affinity":                      {refused: placed},
	"schedulerName":                 {refused: placed},
	"tolerations":                   {refused: placed},
	"priorityClassName":             {refused: placed},
	"priority":                      {refused: placed},
	"preemptionPolicy":              {refused: placed},
	"readinessGates":                {refused: placed},
	"topologySpreadConstraints":     {refused: placed},
	"schedulingGates":               {refused: placed},
	"schedulingGroup":               {refused: placed},
	"overhead":                      {refused: placed},
	"evictionResponders":            {refused: placed},
	"resourceClaims":                {refused: noDevices},
	"serviceAccountName":            {refused: noIdentity},
	"serviceAccount":                {refused: noIdentity},
	"automountServiceAccountToken":  {judge: only(noIdentity, false)},
	"enableServiceLinks":            {judge: only(noService, false)},
	"imagePullSecrets":              {refused: noSecrets},
	"hostNetwork":                   {refused: noNamespace},
	"hostPID":                       {refused: noNamespace},
	"hostIPC":                       {refused: noNamespace},
	"hostUsers":                     {refused: noNamespace},
	"shareProcessNamespace":         {},
	"runtimeClassName":              {},
	"os":                            {parts: true},
	"os.name":                       {judge: only(noWindows, corev1.Linux)},
	"resources":                     {parts: true},
	"resources.limits":              {judge: amounts(corev1.ResourceCPU, corev1.ResourceMemory)},
	"resources.requests":            {judge: amounts(corev1.ResourceCPU, corev1.ResourceMemory)},
	"resources.claims":              {refused: noDevices},

	"securityContext":                          {parts: true},
	"securityContext.runAsUser":                {judge: id},
	"securityContext.runAsGroup":               {judge: id},
	"securityContext.runAsNonRoot":             {},
	"securityContext.supplementalGroups":       {judge: ids},
	"securityContext.supplementalGroupsPolicy": {refused: "a numeric user gets the groups of this object and none of the image's"},
	"securityContext.fsGroup":                  {refused: "an emptyDir is writable for any user, and one host has no other volume to own"},
	"securityContext.fsGroupChangePolicy":      {refused: "an emptyDir is writable for any user, and one host has no other volume to own"},
	"securityContext.sysctls":                  {refused: "a computer's kernel takes no settings from its Sandbox"},
	"securityContext.seLinuxOptions":           {refused: noProfile},
	"securityContext.seLinuxChangePolicy":      {refused: noProfile},
	"securityContext.seccompProfile":           {judge: unconfined},
	"securityContext.appArmorProfile":          {judge: unconfined},
	"securityContext.windowsOptions":           {refused: noWindows},

	"volumes":                         {parts: true},
	"volumes[].name":                  {},
	"volumes[].emptyDir":              {parts: true},
	"volumes[].emptyDir.medium":       {judge: only("one host has the medium Memory and the computer's own disk", corev1.StorageMediumMemory)},
	"volumes[].emptyDir.sizeLimit":    {},
	"volumes[].emptyDir.mode":         {judge: only("an emptyDir is writable for any user", int32(0o777))},
	"volumes[].image":                 {parts: true},
	"volumes[].image.reference":       {judge: image},
	"volumes[].image.pullPolicy":      {judge: pullPolicy},
	"volumes[].persistentVolumeClaim": {refused: noClaims},
	"volumes[].ephemeral":             {refused: noClaims},
	"volumes[].secret":                {refused: noSecrets},
	"volumes[].configMap":             {refused: noSecrets},
	"volumes[].projected":             {refused: noSecrets},
	"volumes[].downwardAPI":           {refused: noVolume},
	"volumes[].hostPath":              {refused: "a computer mounts nothing of its host's files"},
	"volumes[].gcePersistentDisk":     {refused: noVolume},
	"volumes[].awsElasticBlockStore":  {refused: noVolume},
	"volumes[].gitRepo":               {refused: noVolume},
	"volumes[].nfs":                   {refused: noVolume},
	"volumes[].iscsi":                 {refused: noVolume},
	"volumes[].glusterfs":             {refused: noVolume},
	"volumes[].rbd":                   {refused: noVolume},
	"volumes[].flexVolume":            {refused: noVolume},
	"volumes[].cinder":                {refused: noVolume},
	"volumes[].cephfs":                {refused: noVolume},
	"volumes[].flocker":               {refused: noVolume},
	"volumes[].fc":                    {refused: noVolume},
	"volumes[].azureFile":             {refused: noVolume},
	"volumes[].vsphereVolume":         {refused: noVolume},
	"volumes[].quobyte":               {refused: noVolume},
	"volumes[].azureDisk":             {refused: noVolume},
	"volumes[].photonPersistentDisk":  {refused: noVolume},
	"volumes[].portworxVolume":        {refused: noVolume},
	"volumes[].scaleIO":               {refused: noVolume},
	"volumes[].storageos":             {refused: noVolume},
	"volumes[].csi":                   {refused: noVolume},
}

// containerDecisions are those of a container and an init container.
var containerDecisions = map[string]decision{
	"name":                             {},
	"image":                            {judge: image},
	"imagePullPolicy":                  {judge: pullPolicy},
	"command":                          {},
	"args":                             {},
	"workingDir":                       {},
	"ports":                            {parts: true},
	"ports[].name":                     {},
	"ports[].containerPort":            {},
	"ports[].protocol":                 {},
	"ports[].hostPort":                 {refused: "a computer's ports are reached through the computer's own socket"},
	"ports[].hostIP":                   {refused: "a computer's ports are reached through the computer's own socket"},
	"envFrom":                          {refused: noSecrets},
	"env":                              {parts: true},
	"env[].name":                       {},
	"env[].value":                      {},
	"env[].valueFrom":                  {parts: true},
	"env[].valueFrom.fieldRef":         {judge: fieldRef},
	"env[].valueFrom.resourceFieldRef": {refused: "one host reads only " + strings.Join(FieldPaths, ", ") + " into an environment"},
	"env[].valueFrom.configMapKeyRef":  {refused: noSecrets},
	"env[].valueFrom.secretKeyRef":     {refused: noSecrets},
	"env[].valueFrom.fileKeyRef":       {refused: "one host reads only " + strings.Join(FieldPaths, ", ") + " into an environment"},
	"resources":                        {parts: true},
	"resources.limits":                 {judge: amounts(corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage)},
	"resources.requests":               {judge: amounts(corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage)},
	"resources.claims":                 {refused: noDevices},
	"resizePolicy":                     {refused: noResize},
	"restartPolicy":                    {refused: "a container is started again as its Pod's restartPolicy says"},
	"restartPolicyRules":               {refused: "a container is started again as its Pod's restartPolicy says"},
	"volumeMounts":                     {parts: true},
	"volumeMounts[].name":              {},
	"volumeMounts[].readOnly":          {},
	"volumeMounts[].mountPath":         {},
	"volumeMounts[].subPath":           {},
	"volumeMounts[].recursiveReadOnly": {refused: "a volume of a computer has no mounts below it"},
	"volumeMounts[].mountPropagation":  {judge: only("a mount is the container's own", corev1.MountPropagationNone)},
	"volumeMounts[].subPathExpr":       {refused: "write the path in subPath"},
	"volumeMounts[].bindMountOptions":  {refused: "a mount takes no options but readOnly"},
	"volumeDevices":                    {refused: noDevices},
	"livenessProbe":                    {refused: noProbe},
	"readinessProbe":                   {refused: noProbe},
	"startupProbe":                     {refused: noProbe},
	"lifecycle":                        {refused: noHook},
	"terminationMessagePath":           {refused: noMessage},
	"terminationMessagePolicy":         {refused: noMessage},
	"stdin":                            {},
	"stdinOnce":                        {refused: "nothing is attached to a container's input: start a program in a session"},
	"tty":                              {},

	"securityContext":                          {parts: true},
	"securityContext.capabilities":             {parts: true},
	"securityContext.capabilities.add":         {judge: capabilities},
	"securityContext.capabilities.drop":        {judge: capabilities},
	"securityContext.privileged":               {judge: only("a container of a computer is not privileged", false)},
	"securityContext.runAsUser":                {judge: id},
	"securityContext.runAsGroup":               {judge: id},
	"securityContext.runAsNonRoot":             {},
	"securityContext.readOnlyRootFilesystem":   {},
	"securityContext.allowPrivilegeEscalation": {},
	"securityContext.procMount":                {judge: only("a container gets the usual /proc", corev1.DefaultProcMount)},
	"securityContext.seLinuxOptions":           {refused: noProfile},
	"securityContext.seccompProfile":           {judge: unconfined},
	"securityContext.appArmorProfile":          {judge: unconfined},
	"securityContext.windowsOptions":           {refused: noWindows},
}

// FieldPaths are the Pod fields a container's environment may read.
var FieldPaths = []string{"metadata.name", "metadata.namespace", "metadata.uid"}

// only serves a value that is one of want and refuses another with reason.
func only[T comparable](reason string, want ...T) func(reflect.Value) []Refusal {
	return func(v reflect.Value) []Refusal {
		if held, ok := v.Interface().(T); ok && slices.Contains(want, held) {
			return nil
		}
		return []Refusal{{Reason: reason}}
	}
}

// annotationGroup is the group of the annotations that are MICA's.
const annotationGroup = "sandbox.garam.sh/"

// unserved is why one host does not serve an annotation of MICA's.
var unserved = map[string]string{
	"egress-policy":     noEgress,
	"principal":         noEgress,
	"engine-inside":     noEgress,
	"plugins":           onSandbox,
	"restart-requested": onSandbox,
	"plugins-status":    kept,
	"restart-observed":  kept,
	"from-snapshot":     noPool,
	"template-snapshot": noPool,
	"prebake":           noPool,
	"wake-ports":        noService,
	"node-endpoint":     kept,
	"exposed-ports":     kept,
	"suspend-snapshot":  kept,
	"suspend-released":  kept,
}

// annotations refuses each annotation of MICA's that served does not have, or
// whose value served's check refuses. One of another group is kept and not
// read.
func annotations(served map[string]func(string) error) func(reflect.Value) []Refusal {
	return func(v reflect.Value) []Refusal {
		var refusals []Refusal
		held := v.Interface().(map[string]string)
		for _, key := range slices.Sorted(maps.Keys(held)) {
			name, ours := strings.CutPrefix(key, annotationGroup)
			if !ours {
				continue
			}
			at := "[" + key + "]"
			check, ok := served[key]
			if !ok {
				reason := unserved[name]
				switch {
				case key == node.AnnotationProbes:
					reason = "the annotation belongs on the Pod template"
				case reason == "":
					reason = "this release of MICA does not know the annotation"
				}
				refusals = append(refusals, Refusal{at, reason})
				continue
			}
			if err := check(held[key]); err != nil {
				refusals = append(refusals, Refusal{at, err.Error()})
			}
		}
		return refusals
	}
}

// amounts serves positive amounts of the resources named.
func amounts(names ...corev1.ResourceName) func(reflect.Value) []Refusal {
	return func(v reflect.Value) []Refusal {
		var refusals []Refusal
		held := v.Interface().(corev1.ResourceList)
		for _, name := range slices.Sorted(maps.Keys(held)) {
			switch q := held[name]; {
			case !slices.Contains(names, name):
				refusals = append(refusals, Refusal{"." + string(name), noDevices})
			case q.Cmp(resource.Quantity{}) <= 0:
				refusals = append(refusals, Refusal{"." + string(name), "the amount is not more than zero"})
			}
		}
		return refusals
	}
}

// image serves a reference that holds a sha256 digest: micad pulls by digest
// alone.
func image(v reflect.Value) []Refusal {
	if _, _, err := node.SplitImage(v.String()); err != nil {
		return []Refusal{{Reason: "the image is not pinned by a sha256 digest"}}
	}
	return nil
}

// pullPolicy refuses Never. A digest names one content, so the other policies
// ask for the same.
func pullPolicy(v reflect.Value) []Refusal {
	return only("an image that one host lacks is pulled", corev1.PullIfNotPresent, corev1.PullAlways)(v)
}

// fieldRef serves the fields of FieldPaths.
func fieldRef(v reflect.Value) []Refusal {
	ref := v.Interface().(corev1.ObjectFieldSelector)
	if ref.APIVersion != "" && ref.APIVersion != "v1" {
		return []Refusal{{".apiVersion", "one host knows v1"}}
	}
	if !slices.Contains(FieldPaths, ref.FieldPath) {
		return []Refusal{{".fieldPath", "one host reads only " + strings.Join(FieldPaths, ", ") + " into an environment"}}
	}
	return nil
}

// maxID is the largest user or group id of Linux that is not "unchanged".
const maxID = 1<<32 - 2

// id serves a user or group id.
func id(v reflect.Value) []Refusal {
	if n := v.Int(); n < 0 || n > maxID {
		return []Refusal{{Reason: "the value is not an id of Linux"}}
	}
	return nil
}

func ids(v reflect.Value) []Refusal {
	var refusals []Refusal
	for i := range v.Len() {
		refusals = append(refusals, within(i, id(v.Index(i)))...)
	}
	return refusals
}

// Capabilities are the capabilities a computer's guest knows, as a Pod names
// them: without CAP_.
var Capabilities = []string{
	"CHOWN", "DAC_OVERRIDE", "DAC_READ_SEARCH", "FOWNER", "FSETID", "KILL", "SETGID", "SETUID", "SETPCAP",
	"LINUX_IMMUTABLE", "NET_BIND_SERVICE", "NET_BROADCAST", "NET_ADMIN", "NET_RAW", "IPC_LOCK", "IPC_OWNER",
	"SYS_MODULE", "SYS_RAWIO", "SYS_CHROOT", "SYS_PTRACE", "SYS_PACCT", "SYS_ADMIN", "SYS_BOOT", "SYS_NICE",
	"SYS_RESOURCE", "SYS_TIME", "SYS_TTY_CONFIG", "MKNOD", "LEASE", "AUDIT_WRITE", "AUDIT_CONTROL", "SETFCAP",
	"MAC_OVERRIDE", "MAC_ADMIN", "SYSLOG", "WAKE_ALARM", "BLOCK_SUSPEND", "AUDIT_READ", "PERFMON", "BPF",
	"CHECKPOINT_RESTORE",
}

// AllCapabilities names every one of Capabilities.
const AllCapabilities = "ALL"

func capabilities(v reflect.Value) []Refusal {
	var refusals []Refusal
	for i, c := range v.Interface().([]corev1.Capability) {
		if c != AllCapabilities && !slices.Contains(Capabilities, string(c)) {
			refusals = append(refusals, within(i, []Refusal{{Reason: "the value is not a capability's name without CAP_"}})...)
		}
	}
	return refusals
}

// within puts refusals at the index i of their field.
func within(i int, refusals []Refusal) []Refusal {
	for n := range refusals {
		refusals[n].Field = index(i) + refusals[n].Field
	}
	return refusals
}

// unconfined serves the profile Unconfined, which is what a container has.
func unconfined(v reflect.Value) []Refusal {
	if v.FieldByName("Type").String() == "Unconfined" {
		return nil
	}
	return []Refusal{{Reason: noProfile}}
}
