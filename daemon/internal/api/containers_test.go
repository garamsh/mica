package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

func TestContainerCalls_AreUnimplementedUntilServed(t *testing.T) {
	s := &Server{}
	ctx := context.Background()
	_, err := s.CreateContainer(ctx, &v1alpha2.CreateContainerRequest{})
	assert.Equal(t, codes.Unimplemented, grpcstatus.Code(err))
	_, err = s.StartContainer(ctx, &v1alpha2.StartContainerRequest{})
	assert.Equal(t, codes.Unimplemented, grpcstatus.Code(err))
	_, err = s.StopContainer(ctx, &v1alpha2.StopContainerRequest{})
	assert.Equal(t, codes.Unimplemented, grpcstatus.Code(err))
	_, err = s.DeleteContainer(ctx, &v1alpha2.DeleteContainerRequest{})
	assert.Equal(t, codes.Unimplemented, grpcstatus.Code(err))
}

func TestCreateMachine_RefusesThePodFormUntilServed(t *testing.T) {
	_, err := (&Server{}).CreateMachine(context.Background(), &v1alpha2.CreateMachineRequest{Pod: &v1alpha2.PodForm{}})
	assert.Equal(t, codes.Unimplemented, grpcstatus.Code(err))
}
