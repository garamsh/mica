package keeper

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/onehost/admission"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// usual are the capabilities a container has unless its Pod says otherwise:
// containerd's own set, so that a container has on one host what it has on a
// cluster.
var usual = []corev1.Capability{
	"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD",
	"NET_BIND_SERVICE", "NET_RAW", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT",
}

// runOf answers what the container ctr of the Sandbox's Pod is made with, as
// the kubelet and containerd make it from the same Pod.
func runOf(sandbox *v1beta1.Sandbox, ctr corev1.Container) (node.ContainerRun, error) {
	template := sandbox.Spec.PodTemplate
	probes, err := node.ProbesOf(template.ObjectMeta.Annotations)
	if err != nil {
		return node.ContainerRun{}, err
	}
	env, err := envOf(sandbox, ctr)
	if err != nil {
		return node.ContainerRun{}, err
	}
	run := node.ContainerRun{
		Name: ctr.Name, Image: ctr.Image, WorkingDir: ctr.WorkingDir, Env: env,
		Command: expandAll(ctr.Command, env), Args: expandAll(ctr.Args, env),
		User: userOf(template.Spec, ctr), Capabilities: capabilitiesOf(nil), Stdin: ctr.Stdin, Probes: probes,
		CPULimitMillis:   uint64(max(ctr.Resources.Limits.Cpu().MilliValue(), 0)),
		MemoryLimitBytes: uint64(max(ctr.Resources.Limits.Memory().Value(), 0)),
	}
	if pod := template.Spec.SecurityContext; pod != nil {
		for _, gid := range pod.SupplementalGroups {
			run.AdditionalGids = append(run.AdditionalGids, uint32(gid))
		}
	}
	if own := ctr.SecurityContext; own != nil {
		run.ReadOnlyRoot = own.ReadOnlyRootFilesystem != nil && *own.ReadOnlyRootFilesystem
		run.NoNewPrivileges = own.AllowPrivilegeEscalation != nil && !*own.AllowPrivilegeEscalation
		run.Capabilities = capabilitiesOf(own.Capabilities)
	}
	if ctr.TTY {
		run.Terminal = &v1alpha2.TerminalSize{Rows: 24, Columns: 80}
	}
	return run, nil
}

// userOf answers the container's user in the OCI image-config form, empty for
// the image's own.
func userOf(pod corev1.PodSpec, ctr corev1.Container) string {
	u := admission.UserOf(pod, ctr)
	switch {
	case u.User == nil:
		return ""
	case u.Group == nil:
		return strconv.FormatInt(*u.User, 10)
	}
	return strconv.FormatInt(*u.User, 10) + ":" + strconv.FormatInt(*u.Group, 10)
}

// capabilitiesOf answers the usual capabilities without what asked drops and
// then with what it adds, as the runtime API names them.
func capabilitiesOf(asked *corev1.Capabilities) []string {
	held := map[corev1.Capability]bool{}
	set := func(names []corev1.Capability, on bool) {
		for _, name := range names {
			if name != admission.AllCapabilities {
				held[name] = on
				continue
			}
			for _, each := range admission.Capabilities {
				held[corev1.Capability(each)] = on
			}
		}
	}
	set(usual, true)
	if asked != nil {
		set(asked.Drop, false)
		set(asked.Add, true)
	}
	var names []string
	for name, on := range held {
		if on {
			names = append(names, "CAP_"+string(name))
		}
	}
	slices.Sort(names)
	return names
}

// envOf answers the variables the Pod gives the container: HOSTNAME, and those
// it names, each of which may use one named before it as $(NAME).
func envOf(sandbox *v1beta1.Sandbox, ctr corev1.Container) (map[string]string, error) {
	env := map[string]string{"HOSTNAME": sandbox.Name}
	named := map[string]string{}
	for _, e := range ctr.Env {
		value := expand(e.Value, named)
		if e.ValueFrom != nil {
			field, err := fieldOf(sandbox, e.ValueFrom.FieldRef)
			if err != nil {
				return nil, fmt.Errorf("the variable %s: %w", e.Name, err)
			}
			value = field
		}
		named[e.Name], env[e.Name] = value, value
	}
	return env, nil
}

// fieldOf answers the field of the Pod that ref names, one of
// admission.FieldPaths.
func fieldOf(sandbox *v1beta1.Sandbox, ref *corev1.ObjectFieldSelector) (string, error) {
	if ref != nil {
		switch ref.FieldPath {
		case "metadata.name":
			return sandbox.Name, nil
		case "metadata.namespace":
			return sandbox.Namespace, nil
		case "metadata.uid":
			return string(sandbox.UID), nil
		}
	}
	return "", fmt.Errorf("its source is not one of %s", strings.Join(admission.FieldPaths, ", "))
}

func expandAll(values []string, env map[string]string) []string {
	var expanded []string
	for _, value := range values {
		expanded = append(expanded, expand(value, env))
	}
	return expanded
}

// expand replaces each $(NAME) in value with env's, as the kubelet does in a
// Pod's env, command and args: one that env does not hold stays as it is
// written, and $$ is a $.
func expand(value string, env map[string]string) string {
	var out strings.Builder
	for {
		before, after, found := strings.Cut(value, "$")
		out.WriteString(before)
		if !found {
			return out.String()
		}
		value = after
		name, rest, closed := strings.Cut(strings.TrimPrefix(after, "("), ")")
		switch {
		case strings.HasPrefix(after, "$"):
			out.WriteByte('$')
			value = after[1:]
		case strings.HasPrefix(after, "(") && closed:
			if held, ok := env[name]; ok {
				out.WriteString(held)
			} else {
				out.WriteString("$(" + name + ")")
			}
			value = rest
		default:
			out.WriteByte('$')
		}
	}
}
