package nodeauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/garamsh/mvmd/host/internal/node"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

var _ node.SnapshotResources = (*APIServer)(nil)

// snapshotPageSize is how many SandboxSnapshots one list call asks for.
const snapshotPageSize = 500

const snapshotResource = "sandboxsnapshots"

func snapshotsPath() string {
	return "/apis/" + workspaceapi.GroupVersion.Group + "/" + workspaceapi.GroupVersion.Version + "/" + snapshotResource
}

func snapshotPath(namespace, name string) string {
	return "/apis/" + workspaceapi.GroupVersion.Group + "/" + workspaceapi.GroupVersion.Version + "/namespaces/" + url.PathEscape(namespace) + "/" + snapshotResource + "/" + url.PathEscape(name)
}

// translateSnapshot turns a not found or conflict answer about a
// SandboxSnapshot into the sentinel the Snapshotter branches on.
func translateSnapshot(err error) error {
	var se *statusError
	if !errors.As(err, &se) {
		return err
	}
	switch se.code {
	case http.StatusNotFound:
		return fmt.Errorf("%w: %v", node.ErrSnapshotNotFound, err)
	case http.StatusConflict:
		return fmt.Errorf("%w: %v", node.ErrSnapshotConflict, err)
	}
	return err
}

// SandboxSnapshots lists the SandboxSnapshots of every namespace, page by
// page.
func (a *APIServer) SandboxSnapshots(ctx context.Context) ([]workspaceapi.SandboxSnapshot, error) {
	var all []workspaceapi.SandboxSnapshot
	next := ""
	for {
		q := url.Values{"limit": {fmt.Sprint(snapshotPageSize)}}
		if next != "" {
			q.Set("continue", next)
		}
		var page workspaceapi.SandboxSnapshotList
		if err := a.call(ctx, http.MethodGet, snapshotsPath()+"?"+q.Encode(), "", nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.Continue == "" {
			return all, nil
		}
		next = page.Continue
	}
}

// SandboxSnapshot reads one SandboxSnapshot.
func (a *APIServer) SandboxSnapshot(ctx context.Context, namespace, name string) (workspaceapi.SandboxSnapshot, error) {
	var snap workspaceapi.SandboxSnapshot
	err := a.call(ctx, http.MethodGet, snapshotPath(namespace, name), "", nil, &snap)
	return snap, translateSnapshot(err)
}

// SetSnapshotFinalizers replaces a SandboxSnapshot's finalizers by a merge
// patch made against its resource version, so a finalizer another writer
// added since is not dropped.
func (a *APIServer) SetSnapshotFinalizers(ctx context.Context, snap *workspaceapi.SandboxSnapshot, finalizers []string) (string, error) {
	type metadata struct {
		ResourceVersion string   `json:"resourceVersion"`
		Finalizers      []string `json:"finalizers"`
	}
	if finalizers == nil {
		finalizers = []string{}
	}
	patch := struct {
		Metadata metadata `json:"metadata"`
	}{metadata{ResourceVersion: snap.ResourceVersion, Finalizers: finalizers}}
	var out workspaceapi.SandboxSnapshot
	if err := a.call(ctx, http.MethodPatch, snapshotPath(snap.Namespace, snap.Name), mergePatch, patch, &out); err != nil {
		return "", translateSnapshot(err)
	}
	return out.ResourceVersion, nil
}

// SetSnapshotStatus replaces a SandboxSnapshot's status by a merge patch of
// its status subresource made against its resource version.
func (a *APIServer) SetSnapshotStatus(ctx context.Context, snap *workspaceapi.SandboxSnapshot) (string, error) {
	type metadata struct {
		ResourceVersion string `json:"resourceVersion"`
	}
	patch := struct {
		Metadata metadata                           `json:"metadata"`
		Status   workspaceapi.SandboxSnapshotStatus `json:"status"`
	}{metadata{ResourceVersion: snap.ResourceVersion}, snap.Status}
	var out workspaceapi.SandboxSnapshot
	if err := a.call(ctx, http.MethodPatch, snapshotPath(snap.Namespace, snap.Name)+"/status", mergePatch, patch, &out); err != nil {
		return "", translateSnapshot(err)
	}
	return out.ResourceVersion, nil
}

// NodeExists answers whether the cluster holds the Node named name: false
// once a read of it is answered 404.
func (a *APIServer) NodeExists(ctx context.Context, name string) (bool, error) {
	var out struct{}
	err := a.call(ctx, http.MethodGet, nodePath(name), "", nil, &out)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}
