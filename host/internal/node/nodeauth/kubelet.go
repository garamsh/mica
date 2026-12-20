package nodeauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mvmd/host/internal/node"
)

var _ node.PullSecretReader = (*KubeletAPI)(nil)

// KubeletAPI is the API server reached as the node's own kubelet identity
// (system:node:<name>), from the kubelet's kubeconfig on the host. The API
// server's Node authorizer lets that identity read only the Secrets that Pods
// bound to its node refer to, so a node agent that holds it can read a
// Pod's image pull secrets and no other Secret of the cluster.
type KubeletAPI struct {
	base   string
	client *http.Client
}

// kubeconfig is the part of a kubeconfig the kubelet's identity is read from.
type kubeconfig struct {
	CurrentContext string `yaml:"current-context"`
	Clusters       []struct {
		Name    string `yaml:"name"`
		Cluster struct {
			Server   string `yaml:"server"`
			CA       string `yaml:"certificate-authority"`
			CAData   string `yaml:"certificate-authority-data"`
			Insecure bool   `yaml:"insecure-skip-tls-verify"`
		} `yaml:"cluster"`
	} `yaml:"clusters"`
	Users []struct {
		Name string `yaml:"name"`
		User struct {
			Cert    string `yaml:"client-certificate"`
			CertDat string `yaml:"client-certificate-data"`
			Key     string `yaml:"client-key"`
			KeyData string `yaml:"client-key-data"`
		} `yaml:"user"`
	} `yaml:"users"`
	Contexts []struct {
		Name    string `yaml:"name"`
		Context struct {
			Cluster string `yaml:"cluster"`
			User    string `yaml:"user"`
		} `yaml:"context"`
	} `yaml:"contexts"`
}

// NewKubeletAPI answers the API server the kubelet's kubeconfig at path names,
// as the client certificate it names. The certificate files are read again
// when they change, since the kubelet rotates them; a kubeconfig that is
// absent is an error wrapping os.ErrNotExist.
func NewKubeletAPI(path string) (*KubeletAPI, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("the kubelet's kubeconfig: %w", err)
	}
	var cfg kubeconfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("the kubelet's kubeconfig %s: %w", path, err)
	}
	var clusterName, userName string
	for _, c := range cfg.Contexts {
		if c.Name == cfg.CurrentContext {
			clusterName, userName = c.Context.Cluster, c.Context.User
		}
	}
	dir := filepath.Dir(path)
	rel := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	for _, c := range cfg.Clusters {
		if c.Name != clusterName {
			continue
		}
		for _, u := range cfg.Users {
			if u.Name != userName {
				continue
			}
			caPEM, err := dataOrFile(c.Cluster.CAData, rel(c.Cluster.CA))
			if err != nil {
				return nil, fmt.Errorf("the kubelet kubeconfig's cluster CA: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				return nil, errors.New("the kubelet kubeconfig's cluster CA holds no PEM certificate")
			}
			certs := &rotatingCert{certData: u.User.CertDat, certFile: rel(u.User.Cert), keyData: u.User.KeyData, keyFile: rel(u.User.Key)}
			if _, err := certs.get(); err != nil {
				return nil, fmt.Errorf("the kubelet's client certificate: %w", err)
			}
			if _, err := url.Parse(c.Cluster.Server); err != nil || c.Cluster.Server == "" {
				return nil, errors.New("the kubelet kubeconfig names no API server")
			}
			transport := &http.Transport{TLSClientConfig: &tls.Config{
				RootCAs:              pool,
				MinVersion:           tls.VersionTLS12,
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return certs.get() },
			}}
			return &KubeletAPI{base: trimSlash(c.Cluster.Server), client: &http.Client{Transport: transport, Timeout: 30 * time.Second}}, nil
		}
	}
	return nil, errors.New("the kubelet kubeconfig's current context names no cluster and user it holds")
}

func trimSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

// dataOrFile answers PEM given inline as base64, else read from file.
func dataOrFile(data, file string) ([]byte, error) {
	if data != "" {
		return base64.StdEncoding.DecodeString(data)
	}
	return os.ReadFile(file)
}

// rotatingCert is a client certificate and key that are read from their files
// again when either changes, as the kubelet rotates them in place.
type rotatingCert struct {
	certData, certFile, keyData, keyFile string

	mu      sync.Mutex
	cert    *tls.Certificate
	stamp   [2]time.Time
	stamped bool
}

func (r *rotatingCert) get() (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var stamp [2]time.Time
	for i, f := range []string{r.certFile, r.keyFile} {
		if f == "" {
			continue
		}
		info, err := os.Stat(f)
		if err != nil {
			return nil, err
		}
		stamp[i] = info.ModTime()
	}
	if r.cert != nil && r.stamped && stamp == r.stamp {
		return r.cert, nil
	}
	certPEM, err := dataOrFile(r.certData, r.certFile)
	if err != nil {
		return nil, err
	}
	keyPEM, err := dataOrFile(r.keyData, r.keyFile)
	if err != nil {
		return nil, err
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	r.cert, r.stamp, r.stamped = &cert, stamp, true
	return r.cert, nil
}

// PullSecret reads a Secret's type and data as the kubelet identity; one the
// Node authorizer does not allow, a Secret no Pod bound to this node names, is
// an error, and one not held is node.ErrPullSecretNotFound. The error of a
// failed read names the path and the status and holds nothing of the Secret.
func (k *KubeletAPI) PullSecret(ctx context.Context, namespace, name string) (node.PullSecret, error) {
	var secret corev1.Secret
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/secrets/" + url.PathEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.base+path, nil)
	if err != nil {
		return node.PullSecret{}, err
	}
	req.Header.Set("Accept", "application/json")
	if err := doJSON(k.client, req, &secret); err != nil {
		return node.PullSecret{}, translate(err, node.ErrPullSecretNotFound)
	}
	return node.PullSecret{Type: secret.Type, Data: secret.Data}, nil
}
