package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"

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

// PullSecretReader reads what a Pod's image pulls are given credentials from,
// as the node agent's own ServiceAccount: the image pull secrets of a
// ServiceAccount, and a Secret by name. What is not held is
// ErrPullSecretNotFound.
type PullSecretReader interface {
	ServiceAccountPullSecrets(ctx context.Context, namespace, name string) ([]string, error)
	PullSecret(ctx context.Context, namespace, name string) (PullSecret, error)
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

// pullRequest answers the request that pulls ref for a container of the Pod p,
// carrying the credential its Pod's image pull secrets, and its
// ServiceAccount's, hold for ref's registry. A secret that cannot be read, or
// holds none for the registry, leaves the pull anonymous, as the kubelet does;
// a credential is read for the call, not kept, and nothing of one is logged.
func (s *Shim) pullRequest(ctx context.Context, p pod, ref *v1alpha2.ImageRef) *v1alpha2.PullImageRequest {
	req := &v1alpha2.PullImageRequest{Image: ref}
	if s.pullSecrets == nil || s.pods == nil || p.Namespace == "" || p.Name == "" {
		return req
	}
	host := imageHost(ref.GetRepository())
	creds, err := s.registryCredentials(ctx, p, host)
	if err != nil {
		s.log.Warn("image pull secrets not read; the pull is anonymous", "namespace", p.Namespace, "pod", p.Name, "registry", host, "error", err)
		return req
	}
	req.RegistryCredentials = creds
	return req
}

// registryCredentials answers the credential for host from the Pod's image
// pull secrets, then its ServiceAccount's, the first that holds one winning.
func (s *Shim) registryCredentials(ctx context.Context, p pod, host string) (map[string]*v1alpha2.RegistryCredential, error) {
	pod, err := s.pods.Pod(ctx, p.Namespace, p.Name)
	if err != nil {
		return nil, err
	}
	if p.UID != "" && pod.UID != p.UID {
		return nil, errors.New("the Pod is another than the one this node runs")
	}
	var names []string
	for _, r := range pod.Spec.ImagePullSecrets {
		names = append(names, r.Name)
	}
	account := pod.Spec.ServiceAccountName
	if account == "" {
		account = "default"
	}
	fromAccount, err := s.pullSecrets.ServiceAccountPullSecrets(ctx, p.Namespace, account)
	if err != nil && !errors.Is(err, ErrPullSecretNotFound) {
		return nil, err
	}
	names = append(names, fromAccount...)
	seen := map[string]bool{}
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		secret, err := s.pullSecrets.PullSecret(ctx, p.Namespace, name)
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
