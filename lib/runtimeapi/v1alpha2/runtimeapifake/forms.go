package runtimeapifake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// bootSet is a boot set a client added: what runtime info lists of it.
type bootSet struct {
	pb *v1alpha2.BootSet
}

// The limits Create Machine holds a request's files and probes to (runtime-api.md).
const (
	maxFiles       = 64
	maxFileBytes   = 1 << 20
	maxProbes      = 8
	maxProbePeriod = 24 * time.Hour
	maxCmdline     = 2047
)

var (
	bootSetName = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)
	probeName   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,63}$`)
	hexDigest   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// osFormRefusal is the refusal of a call an OS-form Machine, which has no Guest Agent, cannot take.
func osFormRefusal(m *machine) error {
	return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is of the OS form and has no Guest Agent")
}

// validateOSForm refuses an OS-form request that sets a field of the image form, or a command
// line the kernel would not take whole.
func validateOSForm(req *v1alpha2.CreateMachineRequest) error {
	for field, set := range map[string]bool{
		"image_digest": req.GetImageDigest() != "", "root_disk_bytes": req.GetRootDiskBytes() != 0, "kernel": req.GetKernel() != "",
		"command": len(req.GetCommand()) > 0, "args": len(req.GetArgs()) > 0, "env": len(req.GetEnv()) > 0, "user": req.GetUser() != "",
		"files": len(req.GetFiles()) > 0, "working_dir": req.GetWorkingDir() != "", "probes": len(req.GetProbes()) > 0,
		"host_directory": req.GetHostDirectory() != nil,
	} {
		if set {
			return invalid("an OS-form Machine takes no " + field)
		}
	}
	for _, d := range req.GetDisks() {
		if d.GetMountPath() != "" {
			return invalid("an OS-form Machine takes no mount_path, which disk " + d.GetDiskId() + " sets")
		}
	}
	line := req.GetOsBoot().GetKernelCmdline()
	switch {
	case req.GetOsBoot().GetBootSet() == "":
		return invalid("os_boot names no boot set")
	case len(line) > maxCmdline || strings.ContainsAny(line, "\x00\n"):
		return invalid("the kernel command line is too long or holds a NUL or a newline")
	}
	return nil
}

// cleanAbsolute reports whether p is absolute and clean: no "." or ".." element, no empty element
// and no trailing slash.
func cleanAbsolute(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p) == p
}

// validateFiles refuses files beyond the limits, a path twice, a path that is not absolute and
// clean or is under a directory the node keeps, and a mode above 07777.
func validateFiles(files []*v1alpha2.File) error {
	if len(files) > maxFiles {
		return invalid(fmt.Sprintf("files: more than %d", maxFiles))
	}
	seen := map[string]bool{}
	total := 0
	for _, f := range files {
		p := f.GetPath()
		total += len(f.GetContent())
		switch {
		case !cleanAbsolute(p) || p == "/":
			return invalid(fmt.Sprintf("files: the path %q is not absolute and clean", p))
		case under(p, "/proc", "/sys", "/dev", "/run/mvmd"):
			return invalid(fmt.Sprintf("files: the path %q is under a directory the node keeps", p))
		case seen[p]:
			return invalid(fmt.Sprintf("files: the path %q is given twice", p))
		case f.GetMode() > 0o7777:
			return invalid(fmt.Sprintf("files: the mode of %q is above 07777", p))
		case total > maxFileBytes:
			return invalid(fmt.Sprintf("files: the content passes 1 MiB at %q", p))
		}
		seen[p] = true
	}
	return nil
}

func under(p string, dirs ...string) bool {
	for _, d := range dirs {
		if p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

// validateProbes refuses probes the Guest Agent would refuse, naming the probe.
func validateProbes(probes []*v1alpha2.Probe) error {
	if len(probes) > maxProbes {
		return invalid(fmt.Sprintf("probes: more than %d", maxProbes))
	}
	seen := map[string]bool{}
	for _, p := range probes {
		name := p.GetName()
		refuse := func(why string) error { return invalid(fmt.Sprintf("probe %q: %s", name, why)) }
		if !probeName.MatchString(name) {
			return refuse("the name is not 1 to 63 letters, digits, '-', '_' and '.'")
		}
		if seen[name] {
			return refuse("the name is used twice")
		}
		seen[name] = true
		switch k := p.GetKind().(type) {
		case *v1alpha2.Probe_Exec:
			if len(k.Exec.GetArgv()) == 0 {
				return refuse("the exec has no program")
			}
		case *v1alpha2.Probe_Tcp:
			if k.Tcp.GetPort() == 0 || k.Tcp.GetPort() > 65535 {
				return refuse("the port is not 1 to 65535")
			}
		case *v1alpha2.Probe_HttpGet:
			g := k.HttpGet
			switch {
			case g.GetPort() == 0 || g.GetPort() > 65535:
				return refuse("the port is not 1 to 65535")
			case !strings.HasPrefix(g.GetPath(), "/") || len(g.GetPath()) > 2048 || strings.ContainsFunc(g.GetPath(), func(r rune) bool { return r <= ' ' || r >= 0x7f }):
				return refuse("the path does not begin with '/' or holds a space, control or non-ASCII character")
			case g.GetScheme() != "" && g.GetScheme() != "http":
				return refuse("the scheme is not http")
			}
		default:
			return refuse("it has no kind")
		}
		if d := p.GetInitialDelay(); d != nil && (d.AsDuration() < 0 || d.AsDuration() > maxProbePeriod) {
			return refuse("the initial delay is not from 0 to 24 h")
		}
		if d := p.GetPeriod(); d != nil && (d.AsDuration() < time.Millisecond || d.AsDuration() > maxProbePeriod) {
			return refuse("the period is not from 1 ms to 24 h")
		}
		if d := p.GetTimeout(); d != nil && (d.AsDuration() < time.Millisecond || d.AsDuration() > maxProbePeriod) {
			return refuse("the timeout is not from 1 ms to 24 h")
		}
	}
	return nil
}

// resolveUser resolves a user in the OCI image-config form as a guest with only root in its
// passwd and group files would: empty and "root" are 0, a number is itself, and a name other
// than root does not resolve, which fails the start.
func resolveUser(user string) (uint32, uint32, error) {
	name, group, grouped := strings.Cut(user, ":")
	id := func(s string) (uint32, error) {
		if s == "" || s == "root" {
			return 0, nil
		}
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return 0, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, fmt.Sprintf("the user %q does not resolve in the guest", user))
		}
		return uint32(n), nil
	}
	uid, err := id(name)
	if err != nil {
		return 0, 0, err
	}
	if !grouped {
		return uid, 0, nil
	}
	gid, err := id(group)
	return uid, gid, err
}

// AddBootSet implements v1alpha2.RuntimeServiceServer. It hashes the files as they arrive and
// offers the set only once both have their digests.
func (s *Server) AddBootSet(stream grpc.ClientStreamingServer[v1alpha2.AddBootSetRequest, v1alpha2.AddBootSetResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return invalid("the stream ended before its start")
	}
	start := first.GetStart()
	switch {
	case start == nil:
		return invalid("the first message is not the start")
	case !bootSetName.MatchString(start.GetName()):
		return invalid(fmt.Sprintf("%q is not a boot set name", start.GetName()))
	case !hexDigest.MatchString(start.GetKernelDigest()) || !hexDigest.MatchString(start.GetInitrdDigest()):
		return invalid("a digest is not 64 lowercase hexadecimal digits")
	}
	kernel, initrd := sha256.New(), sha256.New()
	inInitrd := false
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch part := msg.GetPart().(type) {
		case *v1alpha2.AddBootSetRequest_KernelChunk:
			if inInitrd {
				return invalid("a chunk of the kernel follows one of the initrd")
			}
			kernel.Write(part.KernelChunk)
		case *v1alpha2.AddBootSetRequest_InitrdChunk:
			inInitrd = true
			initrd.Write(part.InitrdChunk)
		default:
			return invalid("a message after the start is not a chunk")
		}
	}
	if hex.EncodeToString(kernel.Sum(nil)) != start.GetKernelDigest() {
		return invalid("the kernel does not hash to its digest")
	}
	if hex.EncodeToString(initrd.Sum(nil)) != start.GetInitrdDigest() {
		return invalid("the initrd does not hash to its digest")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.bootSets[start.GetName()]; ok {
		if b.pb.GetKernelDigest() != start.GetKernelDigest() || b.pb.GetInitrdDigest() != start.GetInitrdDigest() {
			return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "boot set "+start.GetName()+" is offered with other digests")
		}
		return stream.SendAndClose(&v1alpha2.AddBootSetResponse{BootSet: proto.CloneOf(b.pb)})
	}
	b := &bootSet{pb: &v1alpha2.BootSet{
		Name: start.GetName(), KernelDigest: start.GetKernelDigest(), InitrdDigest: start.GetInitrdDigest(),
		Origin: v1alpha2.BootSetOrigin_BOOT_SET_ORIGIN_ADDED,
	}}
	s.bootSets[start.GetName()] = b
	return stream.SendAndClose(&v1alpha2.AddBootSetResponse{BootSet: proto.CloneOf(b.pb)})
}

// RemoveBootSet implements v1alpha2.RuntimeServiceServer. A Create that resolves a name holds the
// node's lock, so it holds a removal off.
func (s *Server) RemoveBootSet(_ context.Context, req *v1alpha2.RemoveBootSetRequest) (*v1alpha2.RemoveBootSetResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.bootSets[req.GetName()]; !ok {
		return &v1alpha2.RemoveBootSetResponse{}, nil
	}
	for _, id := range slices.Sorted(maps.Keys(s.machines)) {
		if s.machines[id].pb.GetOsBoot().GetBootSet() == req.GetName() {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+id+" names boot set "+req.GetName())
		}
	}
	delete(s.bootSets, req.GetName())
	return &v1alpha2.RemoveBootSetResponse{}, nil
}
