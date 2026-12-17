package command

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/spf13/pflag"

	"github.com/garamsh/mvmd/lib/machineapi"
	libplugin "github.com/garamsh/mvmd/lib/plugin"
	"github.com/garamsh/mvmd/mvmctl/internal/plugin"
)

// pluginTimeout bounds a whole build or push: each Feature's install.sh may run ten minutes.
const pluginTimeout = 2 * time.Hour

var baseImage = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

const pluginBuildLong = `build installs a devcontainer Feature, a directory holding devcontainer-feature.json and
install.sh or an OCI reference such as ghcr.io/devcontainers/features/node:1, with the Features it
dependsOn, in a builder Machine on each --base, through the Machine API as the caller whose
certificate --cert names. It keeps what they wrote under /usr, /opt and /etc and their containerEnv
as the plugin's usr and etc EROFS layers, and adds one plugin per base to the OCI image layout
--output, tagged <version>-<os ID>-<VERSION_ID>-<architecture> (ADR 0122 items 1 and 5). It refuses,
naming the paths, a Feature that writes or removes anything else outside temporary files, caches,
logs and package databases, and one that sets an entrypoint, a lifecycle command or a container
setting. The builder Machine reaches the internet and is deleted at the end. The base needs GNU
find, tar and coreutils; the EROFS is made here with --mkfs-erofs, the converter's pinned
mkfs.erofs where make built it.`

// pluginBuild is mvmctl plugin build.
func pluginBuild(fs *pflag.FlagSet) runner {
	var bases, options, services list
	fs.Var(&bases, "base", "a base image, repository@sha256:<digest>, repeatable: one plugin is built on each")
	fs.Var(&options, "option", "<id>=<value>, an option of the Feature, repeatable")
	fs.Var(&services, "service", "a service the plugin starts, repeatable")
	output := fs.String("output", "", "the OCI image layout directory the plugins are added to")
	api := fs.String("machine-api", "", "the Machine API's URL")
	cert := fs.String("cert", "", "the caller's certificate, PEM")
	key := fs.String("key", "", "the caller's private key, PEM")
	ca := fs.String("ca", "", "the CA the Machine API's certificate is verified against, PEM")
	mkfs := fs.String("mkfs-erofs", "mkfs.erofs", "the mkfs.erofs program")
	cpu := fs.Uint32("cpu", 2, "the builder Machine's vCPUs")
	memory := fs.Uint64("memory-bytes", 4<<30, "the builder Machine's memory")
	disk := fs.Uint64("root-disk-bytes", 16<<30, "the builder Machine's root disk")
	nested := fs.Bool("nested-virtualization", false, "the plugin needs nested virtualization")
	gpu := fs.Bool("gpu", false, "the plugin needs a GPU")
	minMemory := fs.Uint64("min-memory-bytes", 0, "the least memory a workspace using the plugin needs")
	return func(args []string, stdout, stderr io.Writer) error {
		if err := positional(args, 1); err != nil {
			return err
		}
		if err := require(fs, "base", "output", "machine-api", "cert", "key", "ca"); err != nil {
			return err
		}
		for _, b := range bases {
			if !baseImage.MatchString(b) {
				return fmt.Errorf("--base %q is not repository@sha256:<64 hex digits>", b)
			}
		}
		given := map[string]string{}
		for _, o := range options {
			k, v, ok := strings.Cut(o, "=")
			if !ok || k == "" {
				return fmt.Errorf("--option %q is not <id>=<value>", o)
			}
			given[k] = v
		}
		client, err := machineClient(*api, *cert, *key, *ca)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), pluginTimeout)
		defer cancel()
		root, err := readFeature(ctx, args[0])
		if err != nil {
			return err
		}
		steps, err := plugin.Resolve(ctx, root, given, plugin.FetchFeature)
		if err != nil {
			return err
		}
		b := plugin.Builder{API: client, CPU: *cpu, MemoryBytes: *memory, RootDiskBytes: *disk, Progress: stderr}
		descs, err := plugin.Build(ctx, b, steps, plugin.Options{
			Bases: bases, Layout: *output, Mkfs: *mkfs, Services: services,
			Requires: libplugin.Requirements{NestedVirtualization: *nested, GPU: *gpu, MemoryBytes: *minMemory},
		})
		for _, d := range descs {
			_, _ = fmt.Fprintf(stdout, "%s %s\n", d.Annotations["org.opencontainers.image.ref.name"], d.Digest)
		}
		return err
	}
}

// readFeature reads a Feature from a directory, or else from the OCI reference arg.
func readFeature(ctx context.Context, arg string) (plugin.Feature, error) {
	if info, err := os.Stat(arg); err == nil && info.IsDir() {
		return plugin.ReadDir(arg)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return plugin.Feature{}, err
	}
	return plugin.FetchFeature(ctx, arg)
}

// machineClient is a Machine API client with the caller's certificate.
func machineClient(url, cert, key, ca string) (*machineapi.Client, error) {
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(ca)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no certificate", ca)
	}
	hc := &http.Client{Timeout: 15 * time.Minute, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, RootCAs: pool,
	}}}
	return machineapi.New(url, hc)
}

const pluginPushLong = `push copies every tagged plugin of the OCI image layout <layout>, as plugin build wrote it, to
<repository> under the same tags, with the credentials of the Docker configuration (docker login).
With --sign-key, an unencrypted PEM private key (ECDSA P-256 or Ed25519), it also pushes a cosign
signature of each manifest, a Sigstore bundle referring to it, which a TrustPolicy trusting the
public key verifies (ADR 0149 item 3). Without it the plugins are unsigned; cosign sign can sign
them afterwards.`

// pluginPush is mvmctl plugin push.
func pluginPush(fs *pflag.FlagSet) runner {
	keyFile := fs.String("sign-key", "", "a PEM private key to sign each plugin with")
	return func(args []string, stdout, _ io.Writer) error {
		if err := positional(args, 2); err != nil {
			return err
		}
		var key sign.Keypair
		if *keyFile != "" {
			p, err := os.ReadFile(*keyFile)
			if err != nil {
				return err
			}
			if key, err = plugin.LoadKey(p); err != nil {
				return err
			}
		}
		repo, err := plugin.Repository(args[1])
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), pluginTimeout)
		defer cancel()
		pushed, err := plugin.Push(ctx, args[0], repo, key)
		for _, p := range pushed {
			signed := "unsigned"
			if p.Signature != "" {
				signed = "signature " + p.Signature
			}
			_, _ = fmt.Fprintf(stdout, "%s:%s %s %s\n", args[1], p.Tag, p.Digest, signed)
		}
		return err
	}
}
