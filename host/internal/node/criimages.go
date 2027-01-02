package node

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	criv1 "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// CRIImages is the ImageStore of a node's containerd, asked through its CRI
// image service, as the kubelet asks it.
type CRIImages struct {
	conn   *grpc.ClientConn
	client criv1.ImageServiceClient
}

// DialCRIImages answers the image store behind the CRI socket. It connects at
// the first pull, so an absent containerd fails that pull and not the node
// agent's start.
func DialCRIImages(socket string) (*CRIImages, error) {
	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	return &CRIImages{conn: conn, client: criv1.NewImageServiceClient(conn)}, nil
}

// Close closes the connection.
func (c *CRIImages) Close() error { return c.conn.Close() }

// PullImage pulls image into containerd for the runtime handler, with cred
// when the pull is not anonymous.
func (c *CRIImages) PullImage(ctx context.Context, image, handler string, cred *v1alpha2.RegistryCredential) error {
	req := &criv1.PullImageRequest{Image: &criv1.ImageSpec{Image: image, RuntimeHandler: handler}}
	if cred != nil {
		req.Auth = &criv1.AuthConfig{Username: cred.GetUsername(), Password: cred.GetPassword(), IdentityToken: cred.GetIdentityToken()}
	}
	_, err := c.client.PullImage(ctx, req)
	return err
}
