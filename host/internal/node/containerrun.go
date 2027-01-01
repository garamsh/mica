package node

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// ContainerRun is what a container of a Pod's VM is made with, whoever asked
// for it: containerd by an OCI specification, or the keeper of one host by
// the Pod itself.
type ContainerRun struct {
	// Name is the container's in its Pod.
	Name string
	// Image is its image, pinned by digest.
	Image string
	// Command and Args replace the image's entrypoint and arguments as a Pod's
	// command and args do; both empty run the image's own.
	Command, Args []string
	// Env is beside the image's variables and over them.
	Env map[string]string
	// WorkingDir empty is the image's.
	WorkingDir string
	// User is "<user>[:<group>]" in the OCI image-config form; empty is the
	// image's.
	User           string
	AdditionalGids []uint32
	// Capabilities are all that the process keeps.
	Capabilities                  []string
	NoNewPrivileges, ReadOnlyRoot bool
	// CPULimitMillis and MemoryLimitBytes zero are no limit beside the VM's.
	CPULimitMillis, MemoryLimitBytes uint64
	// Terminal is the size of the process's terminal, nil for none.
	Terminal *v1alpha2.TerminalSize
	// Stdin gives the process an input in place of an empty one.
	Stdin bool
	// Probes are the Pod's, which the main container alone is given.
	Probes []*v1alpha2.Probe
}

// root answers whether the process is known to run as uid 0.
func (r ContainerRun) root() bool {
	uid, _, _ := strings.Cut(r.User, ":")
	return uid == "0" || uid == "root"
}

// request answers the runtime API's request for the container with what r
// says: the Machine, the names and the mounts are the caller's.
func (r ContainerRun) request() *v1alpha2.CreateContainerRequest {
	env := make([]*v1alpha2.EnvVar, 0, len(r.Env))
	for _, name := range slices.Sorted(maps.Keys(r.Env)) {
		env = append(env, &v1alpha2.EnvVar{Name: name, Value: r.Env[name]})
	}
	return &v1alpha2.CreateContainerRequest{
		KubernetesName:   r.Name,
		Command:          r.Command,
		Args:             r.Args,
		Env:              env,
		User:             r.User,
		AdditionalGids:   r.AdditionalGids,
		WorkingDir:       r.WorkingDir,
		Capabilities:     r.Capabilities,
		CapabilitiesSet:  true,
		CpuLimitMillis:   r.CPULimitMillis,
		MemoryLimitBytes: r.MemoryLimitBytes,
		Terminal:         r.Terminal,
		Stdin:            r.Stdin,
		NoNewPrivileges:  r.NoNewPrivileges,
		ReadOnlyRoot:     r.ReadOnlyRoot,
	}
}

// containerRun answers what the spec says of its container: the process, the
// limits, the capabilities, no new privileges and a read-only root as
// containerd wrote them from the Pod and the image. Stdin is not in the spec.
func (s *ociSpec) containerRun() (ContainerRun, error) {
	proc := s.Process
	if proc == nil || len(proc.Args) == 0 {
		return ContainerRun{}, invalid(errors.New("the spec has no process args"))
	}
	env, err := proc.envMap()
	if err != nil {
		return ContainerRun{}, invalid(err)
	}
	if _, _, err := s.imageRef(); err != nil {
		return ContainerRun{}, status.Error(codes.FailedPrecondition, err.Error())
	}
	probes, err := s.probes()
	if err != nil {
		return ContainerRun{}, invalid(err)
	}
	name := s.Annotations[annotationContainerName]
	if name == "" {
		return ContainerRun{}, invalid(fmt.Errorf("the spec has no %s annotation", annotationContainerName))
	}
	cpu, memory, err := s.containerLimits()
	if err != nil {
		return ContainerRun{}, invalid(err)
	}
	run := ContainerRun{
		Name:             name,
		Image:            s.Annotations[annotationImageName],
		Command:          proc.Args,
		Env:              env,
		WorkingDir:       proc.Cwd,
		User:             proc.user(),
		AdditionalGids:   proc.User.AdditionalGids,
		Capabilities:     proc.capabilities(),
		NoNewPrivileges:  proc.NoNewPrivileges,
		ReadOnlyRoot:     s.Root != nil && s.Root.Readonly,
		CPULimitMillis:   cpu,
		MemoryLimitBytes: memory,
		Probes:           probes,
	}
	if proc.Terminal {
		run.Terminal = &v1alpha2.TerminalSize{Rows: 24, Columns: 80}
		if cs := proc.ConsoleSize; cs != nil && cs.Height > 0 && cs.Width > 0 {
			run.Terminal = &v1alpha2.TerminalSize{Rows: cs.Height, Columns: cs.Width}
		}
	}
	return run, nil
}
