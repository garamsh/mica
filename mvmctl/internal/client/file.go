// Package client is the Node API's client: the operator's client file and the calls of every
// endpoint init serves (docs/architecture/naru/adr/0017-the-node-api-is-served-by-init-over-mutual-tls-from-its-own-authority-and-naructl-is-its-client.md).
package client

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"os"

	"go.yaml.in/yaml/v3"

	"github.com/garamsh/mvmd/lib/layout/pki"
)

// File is the operator's client file: where to reach Nodes, the Node API authority's certificate
// and the client's own pair, all PEM.
type File struct {
	Endpoints   []string `yaml:"endpoints"`
	CA          string   `yaml:"ca"`
	Certificate string   `yaml:"certificate"`
	Key         string   `yaml:"key"`
}

// AddressPort is Address with port in place of wire.NodeAPIPort.
func AddressPort(s, port string) (string, error) {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.String(), nil
	}
	if a, err := netip.ParseAddr(s); err == nil {
		return net.JoinHostPort(a.String(), port), nil
	}
	return "", fmt.Errorf("%q is not an IP address, with or without a port", s)
}

// Write writes the file to path, mode 0600: it carries a key.
func (f File) Write(path string) error {
	b, err := yaml.Marshal(f)
	if err != nil {
		return err
	}
	return pki.WriteFile(path, b, 0o600)
}

// LoadFile reads a client file. A malformed file is reported without its text: the file carries
// a key, and a parser's message can quote the value it refused.
func LoadFile(path string) (File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return File{}, err
	}
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return File{}, fmt.Errorf("%s is not a client file: endpoints, ca, certificate and key are its fields", path)
	}
	if len(f.Endpoints) == 0 || f.CA == "" || f.Certificate == "" || f.Key == "" {
		return File{}, fmt.Errorf("%s is not a client file: endpoints, ca, certificate and key are all required", path)
	}
	return f, nil
}
