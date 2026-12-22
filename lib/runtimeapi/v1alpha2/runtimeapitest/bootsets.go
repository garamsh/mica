package runtimeapitest

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// addBootSet streams a boot set: the start naming the digests, the kernel's chunks, then the
// initrd's.
func (r *run) addBootSet(name, kernelDigest, initrdDigest string, files *BootSetFiles) (*v1alpha2.BootSet, error) {
	r.t.Helper()
	stream, err := r.c.AddBootSet(r.ctx())
	require.NoError(r.t, err)
	parts := []*v1alpha2.AddBootSetRequest{{Part: &v1alpha2.AddBootSetRequest_Start{Start: &v1alpha2.AddBootSetStart{
		Name: name, KernelDigest: kernelDigest, InitrdDigest: initrdDigest,
	}}}}
	const chunk = 1 << 20
	for rest := files.Kernel; len(rest) > 0; rest = rest[min(chunk, len(rest)):] {
		parts = append(parts, &v1alpha2.AddBootSetRequest{Part: &v1alpha2.AddBootSetRequest_KernelChunk{KernelChunk: rest[:min(chunk, len(rest))]}})
	}
	for rest := files.Initrd; len(rest) > 0; rest = rest[min(chunk, len(rest)):] {
		parts = append(parts, &v1alpha2.AddBootSetRequest{Part: &v1alpha2.AddBootSetRequest_InitrdChunk{InitrdChunk: rest[:min(chunk, len(rest))]}})
	}
	for _, p := range parts {
		if err := stream.Send(p); err != nil {
			break
		}
	}
	resp, err := stream.CloseAndRecv()
	return resp.GetBootSet(), err
}

// bootSet is the boot set runtime info lists under the name, nil when none is.
func (r *run) bootSet(name string) *v1alpha2.BootSet {
	r.t.Helper()
	sets := r.info().GetBootSets()
	assert.True(r.t, slices.IsSortedFunc(sets, func(a, b *v1alpha2.BootSet) int { return strings.Compare(a.GetName(), b.GetName()) }), "boot sets are ordered by name")
	i := slices.IndexFunc(sets, func(s *v1alpha2.BootSet) bool { return s.GetName() == name })
	if i < 0 {
		return nil
	}
	return sets[i]
}

// BootSets checks Add boot set (RA-137) and Remove boot set (RA-138) with the files of
// Config.BootSet, and the OS form of a Machine that names the set (RA-41). A file that does not
// hash to its digest is invalid and offers nothing; an added set is listed by runtime info with its
// digests and origin added, its repeat succeeds, and its name with other digests is a conflict.
// An OS-form request that sets an image field, names a set the node does not offer or gives a
// command line with a newline is invalid; an OS-form Machine reports the set and no image, root
// disk or entrypoint user, boots to Running with no agent, where an exec is a failed precondition,
// and stops. Remove is refused as a failed precondition while the Machine's record names the set
// (RA-140), and once it is deleted removes the set, whose repeat succeeds; a configured set is
// refused as a failed precondition.
func BootSets(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.NotNil(t, cfg.BootSet, "Config.BootSet is required")
	files := cfg.BootSet
	kernelDigest, initrdDigest := sha256Of(files.Kernel), sha256Of(files.Initrd)
	name := r.name("conf-os")

	_, err := r.addBootSet(name, kernelDigest, sha256Of([]byte("not the initrd")), files)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "add a boot set whose initrd is not its digest")
	assert.Contains(t, err.Error(), "initrd", "the refusal names the file")
	assert.Nil(t, r.bootSet(name), "a refused add offers nothing")
	_, err = r.addBootSet("Not_A_Name", kernelDigest, initrdDigest, files)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "add a boot set of a bad name")

	added, err := r.addBootSet(name, kernelDigest, initrdDigest, files)
	require.NoError(t, err, "add the boot set")
	t.Cleanup(func() { _, _ = r.c.RemoveBootSet(r.ctx(), &v1alpha2.RemoveBootSetRequest{Name: name}) })
	want := []any{name, kernelDigest, initrdDigest, v1alpha2.BootSetOrigin_BOOT_SET_ORIGIN_ADDED.String()}
	assert.Equal(t, want, []any{added.GetName(), added.GetKernelDigest(), added.GetInitrdDigest(), added.GetOrigin().String()}, "the set added")
	listed := r.bootSet(name)
	require.NotNil(t, listed, "runtime info lists the set added")
	assert.Equal(t, want, []any{listed.GetName(), listed.GetKernelDigest(), listed.GetInitrdDigest(), listed.GetOrigin().String()}, "the set listed")
	_, err = r.addBootSet(name, kernelDigest, initrdDigest, files)
	require.NoError(t, err, "add the same set again")
	swapped := &BootSetFiles{Kernel: files.Initrd, Initrd: files.Kernel}
	_, err = r.addBootSet(name, initrdDigest, kernelDigest, swapped)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "add the name with other digests")

	r.arm()
	osRequest := func(id string) *v1alpha2.CreateMachineRequest {
		base := r.request(id)
		return &v1alpha2.CreateMachineRequest{
			MachineId: id, RequestId: base.GetRequestId(), Resources: base.GetResources(),
			OsBoot: &v1alpha2.OsBoot{BootSet: name, KernelCmdline: "quiet"},
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*v1alpha2.CreateMachineRequest)
	}{
		{"an image digest", func(q *v1alpha2.CreateMachineRequest) { q.ImageDigest = cfg.ImageDigest }},
		{"a root disk size", func(q *v1alpha2.CreateMachineRequest) { q.RootDiskBytes = 256 << 20 }},
		{"a working directory", func(q *v1alpha2.CreateMachineRequest) { q.WorkingDir = "/srv" }},
		{"a boot set the node does not offer", func(q *v1alpha2.CreateMachineRequest) { q.OsBoot.BootSet = r.name("conf-os-none") }},
		{"a command line with a newline", func(q *v1alpha2.CreateMachineRequest) { q.OsBoot.KernelCmdline = "quiet\ninit=/bin/sh" }},
	} {
		req := osRequest(r.name("conf-os-bad"))
		tc.change(req)
		_, err := r.c.CreateMachine(r.ctx(), req)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "an OS-form create with "+tc.name)
		r.absent(req.GetMachineId(), "an OS-form create with "+tc.name)
	}

	id := r.name("conf-os")
	created, err := r.c.CreateMachine(r.ctx(), osRequest(id))
	require.NoError(t, err, "create an OS-form Machine")
	t.Cleanup(func() {
		if r.exists(id) {
			r.remove(id)
		}
	})
	osForm := func(m *v1alpha2.Machine, after string) {
		t.Helper()
		assert.Equal(t, []any{name, "quiet"}, []any{m.GetOsBoot().GetBootSet(), m.GetOsBoot().GetKernelCmdline()}, "%s: the OS form", after)
		assert.Empty(t, m.GetImageDigest(), "%s: no image", after)
		assert.Zero(t, m.GetRootDiskBytes(), "%s: no root disk", after)
		assert.Nil(t, m.EntrypointUid, "%s: no entrypoint user", after)
		assert.Nil(t, m.GetGuestAgent(), "%s: no Guest Agent", after)
	}
	osForm(created.GetMachine(), "create")
	_, err = r.c.RemoveBootSet(r.ctx(), &v1alpha2.RemoveBootSetRequest{Name: name})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "remove a boot set a Machine's record names")
	assert.NotNil(t, r.bootSet(name), "a refused remove leaves the set offered")

	r.start(id)
	r.state(id, v1alpha2.MachineState_MACHINE_STATE_RUNNING, "a start of the OS form")
	osForm(r.inspect(id), "start")
	exec := r.name("conf-os-exec")
	_, err = r.c.Exec(r.ctx(), r.execRequest(id, exec, r.program("echo", "x")))
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "an exec on an OS-form Machine")
	r.stop(id)
	_, err = r.c.RemoveBootSet(r.ctx(), &v1alpha2.RemoveBootSetRequest{Name: name})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "remove a boot set a Stopped Machine's record names")

	_, err = r.c.DeleteMachine(r.ctx(), &v1alpha2.DeleteMachineRequest{MachineId: id})
	require.NoError(t, err, "delete the OS-form Machine")
	_, err = r.c.RemoveBootSet(r.ctx(), &v1alpha2.RemoveBootSetRequest{Name: name})
	require.NoError(t, err, "remove the boot set no record names")
	assert.Nil(t, r.bootSet(name), "a removed set is not offered")
	_, err = r.c.RemoveBootSet(r.ctx(), &v1alpha2.RemoveBootSetRequest{Name: name})
	require.NoError(t, err, "remove a boot set the node does not hold")

	for _, s := range r.info().GetBootSets() {
		if s.GetOrigin() == v1alpha2.BootSetOrigin_BOOT_SET_ORIGIN_CONFIGURED {
			_, err := r.c.RemoveBootSet(r.ctx(), &v1alpha2.RemoveBootSetRequest{Name: s.GetName()})
			r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "remove the configured boot set "+s.GetName())
		}
	}
}
