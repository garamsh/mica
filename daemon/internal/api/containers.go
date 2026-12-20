package api

import (
	"context"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// notServed is the answer to what release 10 of the runtime API added and this node does not
// serve yet: the Pod form of Create Machine and the container calls.
func notServed(what string) error {
	return grpcstatus.Error(codes.Unimplemented, what+" is not served by this node yet")
}

// refusePodForm answers a Create Machine request of the Pod form as unimplemented, so the node
// does not make an image-less Machine of it.
func refusePodForm(req *v1alpha2.CreateMachineRequest) error {
	if req.GetPod() != nil {
		return notServed("the Pod form of Create Machine")
	}
	return nil
}

// CreateContainer implements v1alpha2.RuntimeServiceServer.
func (s *Server) CreateContainer(context.Context, *v1alpha2.CreateContainerRequest) (*v1alpha2.CreateContainerResponse, error) {
	return nil, notServed("Create container")
}

// StartContainer implements v1alpha2.RuntimeServiceServer.
func (s *Server) StartContainer(context.Context, *v1alpha2.StartContainerRequest) (*v1alpha2.StartContainerResponse, error) {
	return nil, notServed("Start container")
}

// StopContainer implements v1alpha2.RuntimeServiceServer.
func (s *Server) StopContainer(context.Context, *v1alpha2.StopContainerRequest) (*v1alpha2.StopContainerResponse, error) {
	return nil, notServed("Stop container")
}

// DeleteContainer implements v1alpha2.RuntimeServiceServer.
func (s *Server) DeleteContainer(context.Context, *v1alpha2.DeleteContainerRequest) (*v1alpha2.DeleteContainerResponse, error) {
	return nil, notServed("Delete container")
}
