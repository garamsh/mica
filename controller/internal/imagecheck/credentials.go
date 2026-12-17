package imagecheck

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// Credential is what a Pod's pull secret gives for one registry. Its String never shows a value.
type Credential struct {
	Username string
	Password string
	// IdentityToken is an OAuth2 refresh token the registry's token service exchanges.
	IdentityToken string
	// RegistryToken is a bearer token sent to the registry as it is.
	RegistryToken string
}

// String counts the fields set and shows none of their values, so a Credential printed by mistake
// leaks nothing.
func (c Credential) String() string {
	set := 0
	for _, v := range []string{c.Username, c.Password, c.IdentityToken, c.RegistryToken} {
		if v != "" {
			set++
		}
	}
	return fmt.Sprintf("Credential(%d fields set)", set)
}

// Credentials are the credentials of a Pod's pull secrets by registry host. The first secret
// naming a host wins, as kubelet tries a Pod's secrets in order.
type Credentials struct {
	byHost map[string]Credential
}

// Lookup returns the credential for host, as the registry client names it: docker.io is reached at
// registry-1.docker.io, and a pull secret names it index.docker.io or docker.io.
func (c Credentials) Lookup(host string) (Credential, bool) {
	cred, ok := c.byHost[host]
	return cred, ok
}

// Add takes the credentials of one pull secret, keeping those already held for a host.
func (c *Credentials) Add(secret *corev1.Secret) error {
	entries, err := dockerConfigEntries(secret)
	if err != nil {
		return err
	}
	if c.byHost == nil {
		c.byHost = map[string]Credential{}
	}
	for key, entry := range entries {
		cred, err := entry.credential()
		if err != nil {
			return fmt.Errorf("secret %s: registry %s: %w", secret.Name, key, err)
		}
		if host := hostOf(key); c.byHost[host] == (Credential{}) {
			c.byHost[host] = cred
		}
	}
	return nil
}

type dockerConfigEntry struct {
	Username      string `json:"username"`
	Password      string `json:"password"`
	Auth          string `json:"auth"`
	IdentityToken string `json:"identitytoken"`
	RegistryToken string `json:"registrytoken"`
}

func (e dockerConfigEntry) credential() (Credential, error) {
	c := Credential{Username: e.Username, Password: e.Password, IdentityToken: e.IdentityToken, RegistryToken: e.RegistryToken}
	if e.Auth != "" {
		raw, err := base64.StdEncoding.DecodeString(e.Auth)
		if err != nil {
			return Credential{}, errors.New("auth is not base64")
		}
		user, password, ok := strings.Cut(string(raw), ":")
		if !ok {
			return Credential{}, errors.New("auth is not username:password")
		}
		c.Username, c.Password = user, password
	}
	return c, nil
}

// dockerConfigEntries reads a pull secret of type kubernetes.io/dockerconfigjson or
// kubernetes.io/dockercfg, the two kubelet reads. A secret of another type gives nothing.
func dockerConfigEntries(secret *corev1.Secret) (map[string]dockerConfigEntry, error) {
	switch secret.Type {
	case corev1.SecretTypeDockerConfigJson:
		var config struct {
			Auths map[string]dockerConfigEntry `json:"auths"`
		}
		if err := json.Unmarshal(secret.Data[corev1.DockerConfigJsonKey], &config); err != nil {
			return nil, fmt.Errorf("secret %s: %s is not a Docker configuration", secret.Name, corev1.DockerConfigJsonKey)
		}
		return config.Auths, nil
	case corev1.SecretTypeDockercfg:
		var config map[string]dockerConfigEntry
		if err := json.Unmarshal(secret.Data[corev1.DockerConfigKey], &config); err != nil {
			return nil, fmt.Errorf("secret %s: %s is not a Docker configuration", secret.Name, corev1.DockerConfigKey)
		}
		return config, nil
	default:
		return nil, nil
	}
}

// hostOf is the registry host a pull secret's key names. A key may be a URL or carry a path; only
// its host counts, and Docker Hub's names all mean the host the client reaches it at.
func hostOf(key string) string {
	host := key
	if _, rest, ok := strings.Cut(host, "://"); ok {
		host = rest
	}
	host, _, _ = strings.Cut(host, "/")
	host = strings.ToLower(host)
	switch host {
	case "index.docker.io", "docker.io", "registry-1.docker.io":
		return "registry-1.docker.io"
	default:
		return host
	}
}
