package task

import (
	"context"

	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// The Task API calls the shim API does not carry. ADR 0126 item 7 answers
// each as not implemented until it is added as a shim API call of its own;
// containerd's CRI plugin treats that answer as the runtime lacking the
// feature.

func unsupported(call string) error {
	return status.Errorf(codes.Unimplemented, "%s: not part of shim API v1alpha1 (ADR 0126 item 7)", call)
}

// Pids is not carried by the shim API.
func (s *Service) Pids(context.Context, *taskapi.PidsRequest) (*taskapi.PidsResponse, error) {
	return nil, unsupported("pids")
}

// Pause is not carried by the shim API.
func (s *Service) Pause(context.Context, *taskapi.PauseRequest) (*emptypb.Empty, error) {
	return nil, unsupported("pause")
}

// Resume is not carried by the shim API.
func (s *Service) Resume(context.Context, *taskapi.ResumeRequest) (*emptypb.Empty, error) {
	return nil, unsupported("resume")
}

// Checkpoint is not carried by the shim API.
func (s *Service) Checkpoint(context.Context, *taskapi.CheckpointTaskRequest) (*emptypb.Empty, error) {
	return nil, unsupported("checkpoint")
}

// ResizePty is not carried by the shim API.
func (s *Service) ResizePty(context.Context, *taskapi.ResizePtyRequest) (*emptypb.Empty, error) {
	return nil, unsupported("resize pty")
}

// CloseIO is not carried by the shim API. The end of an exec's input still
// reaches it: the node agent reads the stdin FIFO and relays its end, and
// containerd's CRI plugin closes its end of the FIFO before it calls CloseIO,
// logging the not-implemented answer (shim-api.md SA-9).
func (s *Service) CloseIO(context.Context, *taskapi.CloseIORequest) (*emptypb.Empty, error) {
	return nil, unsupported("close io")
}

// Update is not carried by the shim API.
func (s *Service) Update(context.Context, *taskapi.UpdateTaskRequest) (*emptypb.Empty, error) {
	return nil, unsupported("update")
}

// Stats is not carried by the shim API.
func (s *Service) Stats(context.Context, *taskapi.StatsRequest) (*taskapi.StatsResponse, error) {
	return nil, unsupported("stats")
}
