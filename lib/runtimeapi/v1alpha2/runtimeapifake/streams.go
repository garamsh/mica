package runtimeapifake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"strconv"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// extentBytes is the most bytes one extent of a Read disk carries.
const extentBytes = 64 << 10

// maxStreamBytes is the largest disk Create disk from a stream makes: 16 TiB.
const maxStreamBytes = 16 << 40

// zeros is a run of zero bytes to hash the part of a disk past its data with.
var zeros = make([]byte, extentBytes)

// digestOf is the SHA-256 in hex of size bytes that begin with data and are zero after it.
func digestOf(data []byte, size uint64) string {
	h := sha256.New()
	h.Write(data)
	padZeros(h, size-uint64(len(data)))
	return hex.EncodeToString(h.Sum(nil))
}

func padZeros(h hash.Hash, n uint64) {
	for n > 0 {
		k := min(n, uint64(len(zeros)))
		h.Write(zeros[:k])
		n -= k
	}
}

// ReadDisk implements v1alpha2.RuntimeServiceServer. It reads a copy of the bytes taken under the
// node's lock, so a call that changes the disk waits for nothing.
func (s *Server) ReadDisk(req *v1alpha2.ReadDiskRequest, stream grpc.ServerStreamingServer[v1alpha2.ReadDiskResponse]) error {
	if err := req.Validate(); err != nil {
		return invalid(err.Error())
	}
	s.mu.Lock()
	var size uint64
	var fs v1alpha2.Filesystem
	var data []byte
	if id := req.GetSnapshotId(); id != "" {
		snap, ok := s.diskSnapshots[id]
		if !ok {
			s.mu.Unlock()
			return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "the node holds no disk snapshot "+id)
		}
		size, fs, data = snap.pb.GetSizeBytes(), snap.pb.GetFilesystem(), bytes.Clone(snap.data)
	} else {
		d, ok := s.disks[req.GetDiskId()]
		if !ok {
			s.mu.Unlock()
			return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "the node holds no disk "+req.GetDiskId())
		}
		if m, held := s.machines[d.pb.GetHolderMachineId()]; held {
			if st := m.pb.GetState(); st != v1alpha2.MachineState_MACHINE_STATE_CREATED && st != v1alpha2.MachineState_MACHINE_STATE_STOPPED {
				s.mu.Unlock()
				return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+d.pb.GetId()+" is held by Machine "+m.pb.GetId()+", which is "+st.String())
			}
		}
		size, fs, data = d.pb.GetSizeBytes(), d.pb.GetFilesystem(), bytes.Clone(d.data)
	}
	s.mu.Unlock()

	if err := stream.Send(&v1alpha2.ReadDiskResponse{Part: &v1alpha2.ReadDiskResponse_Header{Header: &v1alpha2.DiskStreamHeader{SizeBytes: size, Filesystem: fs}}}); err != nil {
		return err
	}
	for off := 0; off < len(data); off += extentBytes {
		chunk := data[off:min(off+extentBytes, len(data))]
		if !bytes.ContainsFunc(chunk, func(r rune) bool { return r != 0 }) {
			continue
		}
		if err := stream.Send(&v1alpha2.ReadDiskResponse{Part: &v1alpha2.ReadDiskResponse_Extent{Extent: &v1alpha2.DiskExtent{Offset: uint64(off), Data: chunk}}}); err != nil {
			return err
		}
	}
	return stream.Send(&v1alpha2.ReadDiskResponse{Part: &v1alpha2.ReadDiskResponse_Digest{Digest: &v1alpha2.DiskStreamDigest{Sha256: digestOf(data, size)}}})
}

// CreateDiskFromStream implements v1alpha2.RuntimeServiceServer. It reads the whole stream before
// it holds the node's lock, and publishes the disk only when the bytes hash to the digest.
func (s *Server) CreateDiskFromStream(stream grpc.ClientStreamingServer[v1alpha2.CreateDiskFromStreamRequest, v1alpha2.CreateDiskFromStreamResponse]) error {
	var start *v1alpha2.CreateDiskFromStreamStart
	var data []byte
	var end uint64
	digest := ""
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err := msg.Validate(); err != nil {
			return invalid(err.Error())
		}
		switch part := msg.GetPart().(type) {
		case *v1alpha2.CreateDiskFromStreamRequest_Start:
			if start != nil {
				return invalid("a second start")
			}
			start = part.Start
			if err := checkDiskID(start.GetDiskId()); err != nil {
				return err
			}
			if start.GetSizeBytes() > maxStreamBytes {
				return invalid("the size is above 16 TiB")
			}
		case *v1alpha2.CreateDiskFromStreamRequest_Extent:
			x := part.Extent
			switch {
			case start == nil:
				return invalid("an extent before the start")
			case digest != "":
				return invalid("a message after the digest")
			case x.GetOffset() < end:
				return invalid("an extent out of order or overlapping the one before")
			case x.GetOffset()+uint64(len(x.GetData())) > start.GetSizeBytes():
				return invalid("an extent past the size")
			}
			end = x.GetOffset() + uint64(len(x.GetData()))
			if bytes.ContainsFunc(x.GetData(), func(r rune) bool { return r != 0 }) {
				data = append(data, make([]byte, x.GetOffset()-uint64(len(data)))...)
				data = append(data, x.GetData()...)
			}
		case *v1alpha2.CreateDiskFromStreamRequest_Digest:
			switch {
			case start == nil:
				return invalid("a digest before the start")
			case digest != "":
				return invalid("a message after the digest")
			}
			digest = part.Digest.GetSha256()
		}
	}
	switch {
	case start == nil:
		return invalid("the stream carries no start")
	case digest == "":
		return invalid("the stream ends without a digest")
	case digestOf(data, start.GetSizeBytes()) != digest:
		return invalid("the bytes received do not hash to the digest")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.disks[start.GetDiskId()]; ok {
		if d.request != start.GetRequestId() || !proto.Equal(d.created, start) || d.digest != digest {
			return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "disk "+start.GetDiskId()+" exists with another request ID, other parameters or other bytes")
		}
		return stream.SendAndClose(&v1alpha2.CreateDiskFromStreamResponse{Disk: proto.CloneOf(d.pb)})
	}
	d := &disk{
		pb:      &v1alpha2.Disk{Id: start.GetDiskId(), SizeBytes: start.GetSizeBytes(), Filesystem: start.GetFilesystem()},
		created: proto.CloneOf(start), request: start.GetRequestId(), data: data, digest: digest,
	}
	s.disks[start.GetDiskId()] = d
	return stream.SendAndClose(&v1alpha2.CreateDiskFromStreamResponse{Disk: proto.CloneOf(d.pb)})
}

// ConnectGuestPort implements v1alpha2.RuntimeServiceServer. No program of the fake's guests listens
// on a port, so a Running Machine answers as one whose guest refuses it.
func (s *Server) ConnectGuestPort(_ context.Context, req *v1alpha2.ConnectGuestPortRequest) (*v1alpha2.ConnectGuestPortResponse, error) {
	if req.GetMachineId() == "" {
		return nil, invalid("machine_id is empty")
	}
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.lookup(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if state := m.pb.GetState(); state != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is "+state.String()+"; a guest's port needs Running")
	}
	return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "nothing in the guest of Machine "+m.pb.GetId()+" answers on the port")
}

// Console implements v1alpha2.RuntimeServiceServer. The console writes back what a session sends
// it, to that session alone, so a session is given nothing written before it opened. A session
// ends when the client ends its side, or when the Machine leaves Running and Paused.
func (s *Server) Console(stream grpc.BidiStreamingServer[v1alpha2.ConsoleRequest, v1alpha2.ConsoleResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return invalid("the stream ended before its first message")
	}
	if first.GetMachineId() == "" {
		return invalid("the first message names no Machine")
	}
	s.mu.Lock()
	m, err := s.lookup(first.GetMachineId())
	if err == nil && !s.capable(v1alpha2.Capability_CAPABILITY_CONSOLE) {
		err = fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot open a console")
	}
	if err == nil && !m.running() {
		err = fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is "+m.pb.GetState().String()+"; console needs Running or Paused")
	}
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if m.console == nil {
		m.console = make(chan struct{})
	}
	ended := m.console
	s.mu.Unlock()

	inputs := make(chan []byte)
	done := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				done <- err
				return
			}
			select {
			case inputs <- msg.GetInput():
			case <-stream.Context().Done():
				return
			}
		}
	}()
	input := first.GetInput()
	for {
		if len(input) > 0 {
			if err := stream.Send(&v1alpha2.ConsoleResponse{Output: input}); err != nil {
				return err
			}
		}
		select {
		case input = <-inputs:
		case err := <-done:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case <-ended:
			return nil
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
}

// GetImagePull implements v1alpha2.RuntimeServiceServer. The fake's pulls end
// within the call, so none is ever running.
func (s *Server) GetImagePull(_ context.Context, req *v1alpha2.GetImagePullRequest) (*v1alpha2.GetImagePullResponse, error) {
	if req.GetDigest() == "" {
		return nil, invalid("digest is empty")
	}
	return &v1alpha2.GetImagePullResponse{}, nil
}

// PullImage implements v1alpha2.RuntimeServiceServer. An image WithPullable offers is stored at
// once with its size; any other digest fails as a registry that does not hold it does.
func (s *Server) PullImage(_ context.Context, req *v1alpha2.PullImageRequest) (*v1alpha2.PullImageResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	digest := req.GetImage().GetDigest()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.images[digest]; ok {
		return &v1alpha2.PullImageResponse{}, nil
	}
	p, ok := s.pullable[digest]
	if !ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "fetch the manifest: the registry holds no "+req.GetImage().GetRepository()+"@"+digest)
	}
	switch p.mediaType {
	case MediaTypeOCIManifest, MediaTypeOCIIndex, MediaTypeDockerManifest, MediaTypeDockerList:
	default:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "manifest "+digest+" has media type "+strconv.Quote(p.mediaType)+", which is not an OCI or Docker v2 image manifest or index")
	}
	s.images[digest] = &v1alpha2.Image{Digest: digest, SizeBytes: p.sizeBytes, CreatedAt: timestamppb.New(s.now())}
	return &v1alpha2.PullImageResponse{}, nil
}
