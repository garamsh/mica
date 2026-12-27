package api

import (
	"context"

	"github.com/garamsh/mica/daemon/internal/image"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// PullImage makes the image present in the node's cache. The use case's
// errors reach the caller through status, like every other call's.
func (s *Server) PullImage(ctx context.Context, req *v1alpha2.PullImageRequest) (*v1alpha2.PullImageResponse, error) {
	ref := image.Reference{Repository: req.GetImage().GetRepository(), Digest: machine.ImageDigest(req.GetImage().GetDigest())}
	// The credentials are the pull's own: they ride its context and are kept
	// nowhere.
	if err := s.images.Pull(image.WithRegistryCredentials(ctx, credentialsOf(req.GetRegistryCredentials())), ref); err != nil {
		return nil, status(err)
	}
	return &v1alpha2.PullImageResponse{}, nil
}

// GetImagePull reports the pull of the digest the node is running.
func (s *Server) GetImagePull(_ context.Context, req *v1alpha2.GetImagePullRequest) (*v1alpha2.GetImagePullResponse, error) {
	if req.GetDigest() == "" {
		return nil, rejected("digest is empty")
	}
	resp := &v1alpha2.GetImagePullResponse{}
	if p, running := s.images.Progress(machine.ImageDigest(req.GetDigest())); running {
		resp.Pull = &v1alpha2.ImagePull{LayerBytesRead: p.LayerBytesRead, LayerBytesTotal: p.LayerBytesTotal}
	}
	return resp, nil
}

// ListImages and RemoveImage go to the catalog, not the image use case: a
// removal needs the Machine records, the snapshots and the leases Create and
// restore hold (ADR 0067).
func (s *Server) ListImages(ctx context.Context, _ *v1alpha2.ListImagesRequest) (*v1alpha2.ListImagesResponse, error) {
	all, err := s.catalog.ListImages(ctx)
	if err != nil {
		return nil, status(err)
	}
	resp := &v1alpha2.ListImagesResponse{}
	for _, info := range all {
		resp.Images = append(resp.Images, &v1alpha2.Image{Digest: string(info.Digest), SizeBytes: info.SizeBytes, CreatedAt: timeToWire(info.CreatedAt)})
	}
	return resp, nil
}

func (s *Server) RemoveImage(ctx context.Context, req *v1alpha2.RemoveImageRequest) (*v1alpha2.RemoveImageResponse, error) {
	if req.GetDigest() == "" {
		return nil, rejected("digest is empty")
	}
	if err := s.catalog.RemoveImage(ctx, machine.ImageDigest(req.GetDigest())); err != nil {
		return nil, status(err)
	}
	return &v1alpha2.RemoveImageResponse{}, nil
}

// credentialsOf is the registry credentials a Pull image request brings.
func credentialsOf(in map[string]*v1alpha2.RegistryCredential) image.RegistryCredentials {
	out := make(image.RegistryCredentials, len(in))
	for host, c := range in {
		out[host] = image.RegistryCredential{Username: c.GetUsername(), Password: c.GetPassword(), IdentityToken: c.GetIdentityToken()}
	}
	return out
}
