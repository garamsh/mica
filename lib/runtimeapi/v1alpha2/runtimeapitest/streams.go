package runtimeapitest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/prototext"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// readDisk reads a disk or a disk snapshot as a stream and returns its header, the bytes the
// extents place over zeros, and the digest the stream ends with. It requires the extents in
// ascending order, apart, inside the size, and the digest last.
func (r *run) readDisk(req *v1alpha2.ReadDiskRequest) (*v1alpha2.DiskStreamHeader, []byte, string, error) {
	r.t.Helper()
	stream, err := r.c.ReadDisk(r.ctx(), req)
	if err != nil {
		return nil, nil, "", err
	}
	first, err := stream.Recv()
	if err != nil {
		return nil, nil, "", err
	}
	header := first.GetHeader()
	require.NotNil(r.t, header, "a read begins with the header")
	content := make([]byte, header.GetSizeBytes())
	var end uint64
	for {
		msg, err := stream.Recv()
		require.NoError(r.t, err, "a read ends with the digest")
		if d := msg.GetDigest(); d != nil {
			_, err := stream.Recv()
			require.ErrorIs(r.t, err, io.EOF, "nothing follows the digest")
			return header, content, d.GetSha256(), nil
		}
		x := msg.GetExtent()
		require.NotNil(r.t, x, "an extent between the header and the digest")
		require.GreaterOrEqual(r.t, x.GetOffset(), end, "extents ascend and do not overlap")
		end = x.GetOffset() + uint64(len(x.GetData()))
		require.LessOrEqual(r.t, end, header.GetSizeBytes(), "an extent lies inside the size")
		copy(content[x.GetOffset():], x.GetData())
	}
}

// streamDisk sends a Create disk from a stream of the messages and returns its answer.
func (r *run) streamDisk(parts ...*v1alpha2.CreateDiskFromStreamRequest) (*v1alpha2.Disk, error) {
	r.t.Helper()
	stream, err := r.c.CreateDiskFromStream(r.ctx())
	require.NoError(r.t, err)
	for _, p := range parts {
		if err := stream.Send(p); err != nil {
			break
		}
	}
	resp, err := stream.CloseAndRecv()
	return resp.GetDisk(), err
}

func streamStart(id string, size uint64) *v1alpha2.CreateDiskFromStreamRequest {
	return &v1alpha2.CreateDiskFromStreamRequest{Part: &v1alpha2.CreateDiskFromStreamRequest_Start{Start: &v1alpha2.CreateDiskFromStreamStart{
		DiskId: id, RequestId: "req-" + id, SizeBytes: size, Filesystem: v1alpha2.Filesystem_FILESYSTEM_NONE,
	}}}
}

func streamExtent(offset uint64, data []byte) *v1alpha2.CreateDiskFromStreamRequest {
	return &v1alpha2.CreateDiskFromStreamRequest{Part: &v1alpha2.CreateDiskFromStreamRequest_Extent{Extent: &v1alpha2.DiskExtent{Offset: offset, Data: data}}}
}

func streamDigest(sum string) *v1alpha2.CreateDiskFromStreamRequest {
	return &v1alpha2.CreateDiskFromStreamRequest{Part: &v1alpha2.CreateDiskFromStreamRequest_Digest{Digest: &v1alpha2.DiskStreamDigest{Sha256: sum}}}
}

func sha256Of(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// DiskStreams checks Read disk (RA-51) and Create disk from a stream (RA-52) by extents and a
// digest (RA-63): a disk's bytes, written by Create disk's contents, read back as a header, extents
// that place them over zeros, and the SHA-256 of the whole size; a disk made from those extents and
// that digest holds the same bytes, its repeat succeeds, and one whose digest or extents do not
// match is refused as invalid and leaves no disk. A read names exactly one of a disk and a
// snapshot, an unknown disk is not found, and with the disk hotplug capability a disk a Running
// Machine holds is a failed precondition and one a Stopped Machine holds is read.
func DiskStreams(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	_, _, _, err := r.readDisk(&v1alpha2.ReadDiskRequest{})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "read naming neither a disk nor a snapshot")
	_, _, _, err = r.readDisk(&v1alpha2.ReadDiskRequest{DiskId: "a", SnapshotId: "b"})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "read naming a disk and a snapshot")
	_, _, _, err = r.readDisk(&v1alpha2.ReadDiskRequest{DiskId: r.name("conf-stream-none")})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "read an unknown disk")

	const size = 1 << 20
	contents := make([]byte, 64<<10)
	copy(contents, bytes.Repeat([]byte("micad conformance "), 512))
	copy(contents[48<<10:], bytes.Repeat([]byte{0xa5}, 16<<10))
	want := make([]byte, size)
	copy(want, contents)
	src := r.name("conf-stream-src")
	_, err = r.c.CreateDisk(r.ctx(), &v1alpha2.CreateDiskRequest{DiskId: src, RequestId: "req-" + src, SizeBytes: size, Filesystem: v1alpha2.Filesystem_FILESYSTEM_NONE, Contents: contents})
	require.NoError(t, err, "create a disk of the contents")
	r.deleteDiskAtEnd(src)

	header, got, digest, err := r.readDisk(&v1alpha2.ReadDiskRequest{DiskId: src})
	require.NoError(t, err, "read the disk")
	assert.Equal(t, uint64(size), header.GetSizeBytes(), "the header's size")
	assert.Equal(t, v1alpha2.Filesystem_FILESYSTEM_NONE.String(), header.GetFilesystem().String(), "the header's filesystem")
	assert.True(t, bytes.Equal(want, got), "the extents place the disk's bytes over zeros")
	assert.Equal(t, sha256Of(want), digest, "the digest is the SHA-256 of the whole size, zeros counted")

	parts := []*v1alpha2.CreateDiskFromStreamRequest{nil, streamExtent(0, contents[:32<<10]), streamExtent(48<<10, contents[48<<10:]), streamDigest(digest)}
	dst := r.name("conf-stream")
	parts[0] = streamStart(dst, size)
	made, err := r.streamDisk(parts...)
	require.NoError(t, err, "create a disk from the stream")
	r.deleteDiskAtEnd(dst)
	assert.Equal(t, []any{dst, uint64(size), v1alpha2.Filesystem_FILESYSTEM_NONE.String(), ""},
		[]any{made.GetId(), made.GetSizeBytes(), made.GetFilesystem().String(), made.GetHolderMachineId()}, "the disk made")
	_, back, again, err := r.readDisk(&v1alpha2.ReadDiskRequest{DiskId: dst})
	require.NoError(t, err, "read the disk made from the stream")
	assert.Equal(t, digest, again, "the disk made holds the bytes the stream carried")
	assert.True(t, bytes.Equal(want, back))
	_, err = r.streamDisk(parts...)
	require.NoError(t, err, "the same stream again")

	for _, tc := range []struct {
		name  string
		parts func(id string) []*v1alpha2.CreateDiskFromStreamRequest
	}{
		{"a digest that does not match", func(id string) []*v1alpha2.CreateDiskFromStreamRequest {
			return []*v1alpha2.CreateDiskFromStreamRequest{streamStart(id, size), streamExtent(0, contents), streamDigest(sha256Of(contents))}
		}},
		{"an extent past the size", func(id string) []*v1alpha2.CreateDiskFromStreamRequest {
			return []*v1alpha2.CreateDiskFromStreamRequest{streamStart(id, size), streamExtent(size-1, []byte("xy")), streamDigest(digest)}
		}},
		{"extents out of order", func(id string) []*v1alpha2.CreateDiskFromStreamRequest {
			return []*v1alpha2.CreateDiskFromStreamRequest{streamStart(id, size), streamExtent(48<<10, contents[48<<10:]), streamExtent(0, contents[:32<<10]), streamDigest(digest)}
		}},
		{"no digest", func(id string) []*v1alpha2.CreateDiskFromStreamRequest {
			return []*v1alpha2.CreateDiskFromStreamRequest{streamStart(id, size), streamExtent(0, contents)}
		}},
	} {
		id := r.name("conf-stream-bad")
		_, err := r.streamDisk(tc.parts(id)...)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a stream with "+tc.name)
		list, err := r.c.ListDisks(r.ctx(), &v1alpha2.ListDisksRequest{})
		require.NoError(t, err)
		assert.False(t, slices.ContainsFunc(list.GetDisks(), func(d *v1alpha2.Disk) bool { return d.GetId() == id }), "a stream with %s leaves no disk", tc.name)
	}

	if !r.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG) {
		return
	}
	r.arm()
	id := r.name("conf-stream-holder")
	req := r.request(id)
	req.Disks = []*v1alpha2.DiskAttachment{{DiskId: dst}}
	_, err = r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "create a Machine holding the disk")
	t.Cleanup(func() { r.remove(id) })
	r.start(id)
	_, _, _, err = r.readDisk(&v1alpha2.ReadDiskRequest{DiskId: dst})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "read a disk a Running Machine holds")
	r.stop(id)
	_, _, held, err := r.readDisk(&v1alpha2.ReadDiskRequest{DiskId: dst})
	require.NoError(t, err, "read a disk a Stopped Machine holds")
	assert.Equal(t, digest, held, "the Machine left the disk's bytes as they were")
}

// deleteDiskAtEnd deletes the disk when the scenario ends.
func (r *run) deleteDiskAtEnd(id string) {
	r.t.Cleanup(func() {
		if _, err := r.c.DeleteDisk(r.ctx(), &v1alpha2.DeleteDiskRequest{DiskId: id}); err != nil {
			r.t.Errorf("clean up: delete disk %s: %v", id, err)
		}
	})
}

// session is one console session the scenario holds.
type session struct {
	r *run
	s v1alpha2.RuntimeService_ConsoleClient
}

// console opens a session whose first message is first, and returns it with the error its first
// receive ends in when the node refuses it at once.
func (r *run) console(first *v1alpha2.ConsoleRequest) *session {
	r.t.Helper()
	s, err := r.c.Console(r.ctx())
	require.NoError(r.t, err, "open a console stream")
	require.NoError(r.t, s.Send(first), "send the first message")
	return &session{r: r, s: s}
}

// refused requires the session to end in the outcome kind without output.
func (s *session) refused(want v1alpha2.OutcomeKind, call string) {
	s.r.t.Helper()
	_, err := s.s.Recv()
	s.r.kind(err, want, call)
}

// until reads output until it holds marker and returns all it read.
func (s *session) until(marker string) []byte {
	s.r.t.Helper()
	var out []byte
	for !bytes.Contains(out, []byte(marker)) {
		resp, err := s.s.Recv()
		require.NoError(s.r.t, err, "read the console until %q; read %q", marker, out)
		out = append(out, resp.GetOutput()...)
	}
	return out
}

// end closes the client's side and requires the session to end cleanly.
func (s *session) end() {
	s.r.t.Helper()
	require.NoError(s.r.t, s.s.CloseSend())
	for {
		_, err := s.s.Recv()
		if err != nil {
			require.True(s.r.t, errors.Is(err, io.EOF), "the session ends cleanly when the client ends its side: %v", err)
			return
		}
	}
}

// Console checks the console (RA-111, RA-112): without the console capability a session is
// refused as unsupported. With it, a first message naming no Machine is invalid, an unknown
// Machine is not found and a Created one a failed precondition; a Running Machine serves two
// sessions at once, a Pause and a Resume are not held off by them, and a session ends cleanly when
// the client ends its side, leaving the other open. With Config.ConsoleEchoes, the input a session
// sends comes back as its output, and a session opened after another's output is not given that
// output (RA-113).
func Console(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	id := r.name("conf-console")
	r.create(id)
	if !r.capable(v1alpha2.Capability_CAPABILITY_CONSOLE) {
		r.start(id)
		r.console(&v1alpha2.ConsoleRequest{MachineId: id}).refused(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "a console without the capability")
		return
	}
	r.console(&v1alpha2.ConsoleRequest{Input: []byte("x")}).refused(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a first message naming no Machine")
	r.console(&v1alpha2.ConsoleRequest{MachineId: r.name("conf-console-none")}).refused(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "the console of an unknown Machine")
	r.console(&v1alpha2.ConsoleRequest{MachineId: id}).refused(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the console of a Created Machine")

	r.start(id)
	first := r.console(&v1alpha2.ConsoleRequest{MachineId: id})
	second := r.console(&v1alpha2.ConsoleRequest{MachineId: id})
	_, err := r.c.PauseMachine(r.ctx(), &v1alpha2.PauseMachineRequest{MachineId: id})
	require.NoError(t, err, "pause while two sessions are open")
	_, err = r.c.ResumeMachine(r.ctx(), &v1alpha2.ResumeMachineRequest{MachineId: id})
	require.NoError(t, err, "resume while two sessions are open")
	second.end()

	if cfg.ConsoleEchoes {
		before := r.name("before")
		require.NoError(t, first.s.Send(&v1alpha2.ConsoleRequest{Input: []byte(before + "\n")}))
		first.until(before)
		late := r.console(&v1alpha2.ConsoleRequest{MachineId: id, Input: []byte("")})
		after := r.name("after")
		require.NoError(t, late.s.Send(&v1alpha2.ConsoleRequest{Input: []byte(after + "\n")}))
		out := late.until(after)
		assert.NotContains(t, string(out), before, "a session is not given what the console wrote before it opened")
		late.end()
	}
	first.end()
	r.state(id, v1alpha2.MachineState_MACHINE_STATE_RUNNING, "console sessions")
}

// GuestPort checks what Connect guest port refuses (RA-203): the Guest Agent's port and those
// outside the range are invalid, an unknown Machine is not found, and a Created Machine, and a port
// nothing in the guest listens on, a failed precondition.
func GuestPort(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.GreaterOrEqual(t, r.info().GetRelease(), uint32(19), "Connect guest port is release 19")
	r.arm()
	id := r.name("conf-guest-port")
	r.create(id)
	refused := func(machine string, port uint32, want v1alpha2.OutcomeKind, call string) {
		t.Helper()
		_, err := r.c.ConnectGuestPort(r.ctx(), &v1alpha2.ConnectGuestPortRequest{MachineId: machine, Port: port})
		r.kind(err, want, call)
	}
	const port = 40417
	refused(id, port, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a port of a Created Machine")
	r.start(id)
	for _, bad := range []uint32{0, 1024, 1<<32 - 1} {
		refused(id, bad, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, fmt.Sprintf("port %d", bad))
	}
	refused("", port, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a port of no Machine")
	refused(r.name("conf-guest-port-none"), port, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "a port of an unknown Machine")
	refused(id, port, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a port nothing listens on")
	r.state(id, v1alpha2.MachineState_MACHINE_STATE_RUNNING, "refused connections to its guest")
}

// PullImage checks Pull image (RA-126): a reference whose repository carries a tag or a digest,
// or whose digest is a tag, is invalid (RA-131); a digest the registry does not hold fails the
// pull and lists nothing (RA-132); a pull lists the image with its size and when it was stored, a
// repeat succeeds and lists it once, and Remove image unlists it (RA-135).
func PullImage(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.NotNil(t, cfg.PullImage, "Config.PullImage is required")
	ref := cfg.PullImage
	for _, bad := range []*v1alpha2.ImageRef{
		{Repository: ref.GetRepository(), Digest: "latest"},
		{Repository: ref.GetRepository() + ":latest", Digest: ref.GetDigest()},
		{Repository: ref.GetRepository() + "@" + ref.GetDigest(), Digest: ref.GetDigest()},
	} {
		_, err := r.c.PullImage(r.ctx(), &v1alpha2.PullImageRequest{Image: bad})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "pull "+bad.GetRepository()+" "+bad.GetDigest())
	}
	const secret = "conformance-secret-7f3a"
	for name, creds := range map[string]map[string]*v1alpha2.RegistryCredential{
		"a registry named with a scheme":      {"https://registry.example": {Username: "u", Password: secret}},
		"a credential with no password":       {"registry.example": {Username: "u"}},
		"a password beside an identity token": {"registry.example": {Username: "u", Password: secret, IdentityToken: secret}},
	} {
		_, err := r.c.PullImage(r.ctx(), &v1alpha2.PullImageRequest{Image: ref, RegistryCredentials: creds})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "pull with "+name)
		assert.NotContains(t, fmt.Sprint(err), secret, "a refusal does not repeat a secret")
	}
	b := make([]byte, 32)
	copy(b, []byte(r.name("conf-pull-absent")))
	absent := "sha256:" + hex.EncodeToString(b)
	_, err := r.c.PullImage(r.ctx(), &v1alpha2.PullImageRequest{Image: &v1alpha2.ImageRef{Repository: ref.GetRepository(), Digest: absent}})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "pull a digest the registry does not hold")
	assert.Nil(t, r.image(absent), "a failed pull lists nothing")
	require.Nil(t, r.image(ref.GetDigest()), "the setup: Config.PullImage is an image the node does not hold")

	// Credentials for a registry the image is not pulled from are not used and do not fail the pull.
	_, err = r.c.PullImage(r.ctx(), &v1alpha2.PullImageRequest{Image: ref, RegistryCredentials: map[string]*v1alpha2.RegistryCredential{
		"unrelated.invalid": {Username: "u", Password: secret}, "unrelated.invalid:5000": {IdentityToken: secret},
	}})
	require.NoError(t, err, "pull the image with credentials for another registry")
	t.Cleanup(func() { _, _ = r.c.RemoveImage(r.ctx(), &v1alpha2.RemoveImageRequest{Digest: ref.GetDigest()}) })
	pulled := r.image(ref.GetDigest())
	require.NotNil(t, pulled, "a pull lists the image")
	assert.Positive(t, pulled.GetSizeBytes(), "the disk space the image's files occupy")
	assert.NotNil(t, pulled.GetCreatedAt(), "when the node stored the image")
	_, err = r.c.PullImage(r.ctx(), &v1alpha2.PullImageRequest{Image: ref})
	require.NoError(t, err, "pull an image the node holds")
	list, err := r.c.ListImages(r.ctx(), &v1alpha2.ListImagesRequest{})
	require.NoError(t, err)
	assert.NotContains(t, prototext.Format(list), secret, "registry credentials are input only: no response returns one")
	n := 0
	for _, im := range list.GetImages() {
		if im.GetDigest() == ref.GetDigest() {
			n++
		}
	}
	assert.Equal(t, 1, n, "a repeat lists the image once")

	_, err = r.c.RemoveImage(r.ctx(), &v1alpha2.RemoveImageRequest{Digest: ref.GetDigest()})
	require.NoError(t, err, "remove the image pulled")
	assert.Nil(t, r.image(ref.GetDigest()), "Remove image unlists it")
}

// image is the listed image of the digest, nil when none is.
func (r *run) image(digest string) *v1alpha2.Image {
	r.t.Helper()
	list, err := r.c.ListImages(r.ctx(), &v1alpha2.ListImagesRequest{})
	require.NoError(r.t, err, "list images")
	i := slices.IndexFunc(list.GetImages(), func(im *v1alpha2.Image) bool { return im.GetDigest() == digest })
	if i < 0 {
		return nil
	}
	return list.GetImages()[i]
}

// PullDockerImage checks that a pull takes a Docker image manifest v2 schema 2 image as an OCI
// one and fails a Docker schema 1 manifest (RA-130): the first is listed by the digest the pull
// named and removed, the second lists nothing.
func PullDockerImage(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.NotNil(t, cfg.PullDockerImage, "Config.PullDockerImage is required")
	require.NotNil(t, cfg.PullSchema1Image, "Config.PullSchema1Image is required")
	ref := cfg.PullDockerImage
	require.Nil(t, r.image(ref.GetDigest()), "the setup: Config.PullDockerImage is an image the node does not hold")
	_, err := r.c.PullImage(r.ctx(), &v1alpha2.PullImageRequest{Image: ref})
	require.NoError(t, err, "pull a Docker v2 schema 2 image")
	t.Cleanup(func() { _, _ = r.c.RemoveImage(r.ctx(), &v1alpha2.RemoveImageRequest{Digest: ref.GetDigest()}) })
	pulled := r.image(ref.GetDigest())
	require.NotNil(t, pulled, "the pull lists the image by the digest it named")
	assert.Positive(t, pulled.GetSizeBytes())
	progress, err := r.c.GetImagePull(r.ctx(), &v1alpha2.GetImagePullRequest{Digest: ref.GetDigest()})
	require.NoError(t, err, "ask for the pull of an image already pulled")
	assert.Nil(t, progress.GetPull(), "no pull is running")
	_, err = r.c.GetImagePull(r.ctx(), &v1alpha2.GetImagePullRequest{})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "ask for a pull and name no digest")
	_, err = r.c.RemoveImage(r.ctx(), &v1alpha2.RemoveImageRequest{Digest: ref.GetDigest()})
	require.NoError(t, err, "remove the image pulled")

	_, err = r.c.PullImage(r.ctx(), &v1alpha2.PullImageRequest{Image: cfg.PullSchema1Image})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "pull a Docker schema 1 manifest")
	assert.Nil(t, r.image(cfg.PullSchema1Image.GetDigest()), "a failed pull lists nothing")
}
