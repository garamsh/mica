package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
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
	return PullSecret{}, n.Err()
}

// Err is the refusal: ErrNoPullIdentity, with the cause.
func (n NoPullIdentity) Err() error { return fmt.Errorf("%w: %v", ErrNoPullIdentity, n.Cause) }

// SetPullSecrets sets the reader of the secrets a Pod's image pulls carry
// credentials from; with none, or with no Pod reader, every pull is anonymous.
func (s *Shim) SetPullSecrets(r PullSecretReader) { s.pullSecrets = r }

// hubHost is the host Docker Hub's images are pulled from.
const hubHost = "index.docker.io"

// imageHost answers the registry host, with its port, of an image
// repository: its first path component when that names a host, else Docker
// Hub's.
func imageHost(repository string) string {
	host, _ := imageRef(repository)
	return host
}

// imageRef answers the registry host, with its port, of an image repository,
// and the path of the image in it (Docker Hub's when no host is named).
func imageRef(repository string) (host, path string) {
	first, rest, found := strings.Cut(repository, "/")
	if !found || !(strings.ContainsAny(first, ".:") || first == "localhost") {
		return hubHost, strings.Trim(repository, "/")
	}
	return registryName(first), strings.Trim(rest, "/")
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
// A pull that runs long is reported on the Pod.
func (s *Shim) pullImage(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, p pod, ref *v1alpha2.ImageRef) error {
	req, err := s.pullRequest(ctx, p, ref)
	if err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	stop := s.reportPull(ctx, runtime, p, ref)
	_, err = runtime.PullImage(ctx, req)
	stop()
	if err != nil {
		if code, gave := gaveUpWith(ctx, err); gave {
			return s.gaveUp(ctx, p, ref, code)
		}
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
	host, path := imageRef(ref.GetRepository())
	creds, err := s.registryCredentials(ctx, p, host, path)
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

// registryCredentials answers the credential for the image at path in host
// from the Pod's image pull secrets, as the kubelet's keyring does: of every
// entry whose key matches, the one with the longest path wins, the first
// secret's on a tie.
func (s *Shim) registryCredentials(ctx context.Context, p pod, host, repoPath string) (map[string]*v1alpha2.RegistryCredential, error) {
	pod, err := s.pods.Pod(ctx, p.Namespace, p.Name)
	if err != nil {
		return nil, err
	}
	if p.UID != "" && pod.UID != p.UID {
		return nil, errors.New("the Pod is another than the one this node runs")
	}
	var best *v1alpha2.RegistryCredential
	bestRank := -1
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
		if c, rank := credentialFor(secret, host, repoPath); c != nil && rank > bestRank {
			best, bestRank = c, rank
		}
	}
	if best == nil {
		return nil, nil
	}
	return map[string]*v1alpha2.RegistryCredential{host: best}, nil
}

// dockerAuth is an entry of a Docker config's auths.
type dockerAuth struct {
	Username      string `json:"username"`
	Password      string `json:"password"`
	Auth          string `json:"auth"`
	IdentityToken string `json:"identitytoken"`
}

// credentialFor answers the credential a dockerconfigjson or dockercfg
// Secret holds for the image at path in the registry host, and its rank, or
// nil: another type, an unreadable file or no key that matches. A key is a
// host, which may be a glob (`*.example.com`, one label per `*`), and
// optionally a path that is a prefix of the image's, by path component; of the
// keys that match, the longest path ranks highest, and an exact host before a
// glob (the kubelet's keyring order).
func credentialFor(secret PullSecret, host, repoPath string) (*v1alpha2.RegistryCredential, int) {
	var auths map[string]dockerAuth
	switch secret.Type {
	case corev1.SecretTypeDockerConfigJson:
		var cfg struct {
			Auths map[string]dockerAuth `json:"auths"`
		}
		if json.Unmarshal(secret.Data[corev1.DockerConfigJsonKey], &cfg) != nil {
			return nil, -1
		}
		auths = cfg.Auths
	case corev1.SecretTypeDockercfg:
		if json.Unmarshal(secret.Data[corev1.DockerConfigKey], &auths) != nil {
			return nil, -1
		}
	default:
		return nil, -1
	}
	var best *v1alpha2.RegistryCredential
	bestRank := -1
	for _, key := range sortedKeys(auths) {
		rank := keyRank(key, host, repoPath)
		if rank < 0 || rank <= bestRank {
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
			best, bestRank = &v1alpha2.RegistryCredential{Username: a.Username, Password: a.Password}, rank
		case a.IdentityToken != "":
			best, bestRank = &v1alpha2.RegistryCredential{IdentityToken: a.IdentityToken}, rank
		}
	}
	return best, bestRank
}

// keyRank answers how well a pull secret's key names the image at path in
// host: -1 when it does not, else the length of the key's path, doubled and
// raised by one for an exact host.
func keyRank(key, host, repoPath string) int {
	name := strings.ToLower(strings.TrimSpace(key))
	if _, rest, ok := strings.Cut(name, "://"); ok {
		name = rest
	}
	keyHost, keyPath, _ := strings.Cut(name, "/")
	keyPath = strings.Trim(keyPath, "/")
	exact := registryName(keyHost) == host
	if !exact && !(strings.Contains(keyHost, "*") && globHost(keyHost, host)) {
		return -1
	}
	// Docker Hub's v1 key is a URL whose path is no repository's.
	if keyPath != "" && !(keyPath == repoPath || strings.HasPrefix(repoPath, keyPath+"/")) {
		if !(registryName(keyHost) == hubHost && keyPath == "v1") {
			return -1
		}
		keyPath = ""
	}
	rank := 2 * len(keyPath)
	if exact {
		rank++
	}
	return rank
}

// globHost answers whether a glob host names host: the same number of
// dot-separated labels, each matching as a path.Match pattern does.
func globHost(glob, host string) bool {
	g, h := strings.Split(glob, "."), strings.Split(host, ".")
	if len(g) != len(h) {
		return false
	}
	for i := range g {
		if ok, err := path.Match(g[i], h[i]); err != nil || !ok {
			return false
		}
	}
	return true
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
