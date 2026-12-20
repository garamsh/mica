package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// ErrPullSecretNotFound is a Secret or ServiceAccount the API server does not
// hold.
var ErrPullSecretNotFound = errors.New("not found")

// PullSecret is what the node agent reads of a Secret: its type and data.
type PullSecret struct {
	Type corev1.SecretType
	Data map[string][]byte
}

// ErrNoPullIdentity is a node agent that cannot read a Pod's image pull
// secrets as its node: it has no kubelet identity to read them with, and it
// does not read them as anything wider.
var ErrNoPullIdentity = errors.New("the node agent has no kubelet identity to read image pull secrets with")

// PullSecretReader reads a Secret a Pod names as an image pull secret, by
// name, as the node's own kubelet identity (system:node:<name>), which the
// API server's Node authorizer allows only the Secrets of Pods bound to the
// node. What is not held is ErrPullSecretNotFound.
type PullSecretReader interface {
	PullSecret(ctx context.Context, namespace, name string) (PullSecret, error)
}

// NoPullIdentity is the reader of a node agent that has no kubelet identity:
// every read is ErrNoPullIdentity, with cause.
type NoPullIdentity struct{ Cause error }

// PullSecret refuses the read.
func (n NoPullIdentity) PullSecret(context.Context, string, string) (PullSecret, error) {
	return PullSecret{}, fmt.Errorf("%w: %v", ErrNoPullIdentity, n.Cause)
}

// SetPullSecrets sets the reader of the secrets a Pod's image pulls carry
// credentials from; with none, or with no Pod reader, every pull is anonymous.
func (s *Shim) SetPullSecrets(r PullSecretReader) { s.pullSecrets = r }

// hubHost is the host Docker Hub's images are pulled from.
const hubHost = "index.docker.io"

// imageHost answers the registry host, with its port, of an image
// repository: its first path component when that names a host, else Docker
// Hub's.
func imageHost(repository string) string {
	first, _, found := strings.Cut(repository, "/")
	if !found || !(strings.ContainsAny(first, ".:") || first == "localhost") {
		return hubHost
	}
	return registryName(first)
}

// registryName answers the host, with its port, a pull secret's registry
// names: lower case, with its scheme and path removed. Docker Hub's names are
// one.
func registryName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if _, rest, ok := strings.Cut(name, "://"); ok {
		name = rest
	}
	name, _, _ = strings.Cut(name, "/")
	if name == "docker.io" || name == "registry-1.docker.io" {
		return hubHost
	}
	return name
}

// pullImage pulls ref on the runtime for a container of the Pod p with the
// credential its image pull secrets hold. A node agent with no kubelet
// identity refuses it, as a failed precondition, when the Pod names a secret.
func (s *Shim) pullImage(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, p pod, ref *v1alpha2.ImageRef) error {
	req, err := s.pullRequest(ctx, p, ref)
	if err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	if _, err := runtime.PullImage(ctx, req); err != nil {
		return runtimeError("pull image "+ref.GetRepository()+"@"+ref.GetDigest(), err)
	}
	return nil
}

// pullRequest answers the request that pulls ref for a container of the Pod p,
// carrying the credential its image pull secrets hold for ref's registry (the
// Pod's own, which the ServiceAccount admission controller filled in from its
// ServiceAccount's). A Pod with none pulls anonymously. A secret that cannot
// be read leaves the pull anonymous, as the kubelet does, but a node agent
// with no kubelet identity refuses the pull of a Pod that names a secret with
// ErrNoPullIdentity. A credential is read for the call, not kept, and nothing
// of one is logged.
func (s *Shim) pullRequest(ctx context.Context, p pod, ref *v1alpha2.ImageRef) (*v1alpha2.PullImageRequest, error) {
	req := &v1alpha2.PullImageRequest{Image: ref}
	if s.pullSecrets == nil || s.pods == nil || p.Namespace == "" || p.Name == "" {
		return req, nil
	}
	host := imageHost(ref.GetRepository())
	creds, err := s.registryCredentials(ctx, p, host)
	switch {
	case errors.Is(err, ErrNoPullIdentity):
		return nil, fmt.Errorf("pull image %s for Pod %s/%s, which names an image pull secret: %w", ref.GetRepository(), p.Namespace, p.Name, err)
	case err != nil:
		s.log.Warn("image pull secrets not read; the pull is anonymous", "namespace", p.Namespace, "pod", p.Name, "registry", host, "error", err)
		return req, nil
	}
	req.RegistryCredentials = creds
	return req, nil
}

// registryCredentials answers the credential for host from the Pod's image
// pull secrets, the first that holds one winning.
func (s *Shim) registryCredentials(ctx context.Context, p pod, host string) (map[string]*v1alpha2.RegistryCredential, error) {
	pod, err := s.pods.Pod(ctx, p.Namespace, p.Name)
	if err != nil {
		return nil, err
	}
	if p.UID != "" && pod.UID != p.UID {
		return nil, errors.New("the Pod is another than the one this node runs")
	}
	seen := map[string]bool{}
	for _, ref := range pod.Spec.ImagePullSecrets {
		if ref.Name == "" || seen[ref.Name] {
			continue
		}
		seen[ref.Name] = true
		secret, err := s.pullSecrets.PullSecret(ctx, p.Namespace, ref.Name)
		if errors.Is(err, ErrPullSecretNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if c := credentialFor(secret, host); c != nil {
			return map[string]*v1alpha2.RegistryCredential{host: c}, nil
		}
	}
	return nil, nil
}

// dockerAuth is an entry of a Docker config's auths.
type dockerAuth struct {
	Username      string `json:"username"`
	Password      string `json:"password"`
	Auth          string `json:"auth"`
	IdentityToken string `json:"identitytoken"`
}

// credentialFor answers the credential a dockerconfigjson or dockercfg
// Secret holds for the registry host, or nil: another type, an unreadable
// file or no entry for the host.
func credentialFor(secret PullSecret, host string) *v1alpha2.RegistryCredential {
	var auths map[string]dockerAuth
	switch secret.Type {
	case corev1.SecretTypeDockerConfigJson:
		var cfg struct {
			Auths map[string]dockerAuth `json:"auths"`
		}
		if json.Unmarshal(secret.Data[corev1.DockerConfigJsonKey], &cfg) != nil {
			return nil
		}
		auths = cfg.Auths
	case corev1.SecretTypeDockercfg:
		if json.Unmarshal(secret.Data[corev1.DockerConfigKey], &auths) != nil {
			return nil
		}
	default:
		return nil
	}
	for _, key := range sortedKeys(auths) {
		if registryName(key) != host {
			continue
		}
		a := auths[key]
		if a.Auth != "" && a.Password == "" {
			if raw, err := base64.StdEncoding.DecodeString(a.Auth); err == nil {
				a.Username, a.Password, _ = strings.Cut(string(raw), ":")
			}
		}
		switch {
		case a.Username != "" && a.Password != "":
			return &v1alpha2.RegistryCredential{Username: a.Username, Password: a.Password}
		case a.IdentityToken != "":
			return &v1alpha2.RegistryCredential{IdentityToken: a.IdentityToken}
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// podOf answers the Pod of a held sandbox, empty when it is not held.
func (s *Shim) podOf(sandboxID string) pod {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.recs.Containers[sandboxID]; ok {
		return c.Pod
	}
	return pod{}
}
