package command

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/layout"
	"github.com/garamsh/mvmd/mvmctl/internal/client"
)

const hostCallTimeout = callTimeout * 10

// hostOf is h with the region and the labels as key=value pairs.
func hostOf(h *layout.Host, region string, labels list) (*layout.Host, error) {
	h.Region, h.Labels = region, map[string]string{}
	for _, l := range labels {
		k, v, ok := strings.Cut(l, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("--host-label %q is not <key>=<value>", l)
		}
		h.Labels[k] = v
	}
	return h, nil
}

// caller is who a command acts as: a client file (--config) or a person the signer issued a
// certificate to (--identity), which a host that joined from the install seed accepts on its host API
// and on its Node API (naru ADR 0080, naru ADR 0100).
type caller struct {
	fs                                                     *pflag.FlagSet
	config, endpoint, serverName, identity, passfn, hostCA *string
}

func newCaller(fs *pflag.FlagSet, configUsage string) caller {
	return caller{
		fs:         fs,
		config:     fs.String("config", "", configUsage),
		endpoint:   fs.String("endpoint", "", "the address of the host or Node, an IP address with or without a port (default the client file's first endpoint)"),
		serverName: serverNameFlag(fs),
		identity:   fs.String("identity", "", "in place of --config, the person file mvmctl operator person wrote from a certificate the signer issued; needs --passphrase-file, --host-ca and --endpoint"),
		passfn:     fs.String("passphrase-file", "", "a file holding the passphrase of the person file"),
		hostCA:     fs.String("host-ca", "", "with --identity, the authority the host's certificate chains to, PEM: mvmctl signer ca --authority host"),
	}
}

// check refuses a command given a number of arguments other than positional, or none of --config and
// --identity, or both, or an --identity without what it dials with.
func (c caller) check(args []string, n int) error {
	if err := positional(args, n); err != nil {
		return err
	}
	set := setFlags(c.fs)
	switch {
	case set["config"] && set["identity"]:
		return errors.New("--config and --identity are two ways to name the caller: give one")
	case set["identity"]:
		if err := require(c.fs, "passphrase-file", "host-ca", "endpoint"); err != nil {
			return err
		}
	case set["config"]:
		if err := needs(c.fs, "identity", "passphrase-file", "host-ca"); err != nil {
			return err
		}
	default:
		return errors.New("--config or --identity is required")
	}
	return nil
}

// file returns the client file the caller dials with.
func (c caller) file() (client.File, error) {
	if *c.identity == "" {
		return client.LoadFile(*c.config)
	}
	return personClientFile(*c.identity, *c.passfn, *c.hostCA, *c.endpoint)
}

// personClientFile is the client file of the person file at personPath, opened with the passphrase
// in passPath, that dials endpoint and trusts the host authority in hostCAPath.
func personClientFile(personPath, passPath, hostCAPath, endpoint string) (client.File, error) {
	pass, err := passphrase(passPath)
	if err != nil {
		return client.File{}, err
	}
	data, err := os.ReadFile(personPath)
	if err != nil {
		return client.File{}, fmt.Errorf("read the person file: %w", err)
	}
	p, err := identity.DecryptPerson(pass, data)
	if err != nil {
		return client.File{}, err
	}
	warnRenewal(personNotice, personPath, p.Cert, time.Now())
	ca, err := os.ReadFile(hostCAPath)
	if err != nil {
		return client.File{}, fmt.Errorf("read the host authority: %w", err)
	}
	return client.PersonFile(p, string(ca), []string{endpoint})
}
