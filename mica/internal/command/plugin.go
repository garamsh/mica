package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/spf13/pflag"

	libplugin "github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/runtimeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/mica/internal/plugin"
)

// pluginTimeout bounds a whole build or push: each Feature's install.sh may run ten minutes.
const pluginTimeout = 2 * time.Hour

var baseImage = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

const pluginBuildLong = `build installs a devcontainer Feature, a directory holding devcontainer-feature.json and
install.sh or an OCI reference such as ghcr.io/devcontainers/features/node:1, with the Features it
dependsOn, in a builder VM on each --base, through the runtime API of the micad whose socket
--runtime names, on the node it runs on (ADR 0185). The VM is created fenced and its own fence is
renewed while the build runs, so a build that ends without deleting it leaves it at most two
minutes; the node's deadline is its client's, and a node whose deadline is not armed is refused.
It keeps what they wrote under /usr, /opt and /etc and their containerEnv
as the plugin's usr and etc EROFS layers, and adds one plugin per base to the OCI image layout
--output, tagged <version>-<os ID>-<VERSION_ID>-<architecture> (ADR 0122 items 1 and 5). It refuses,
naming the paths, a Feature that writes or removes anything else outside temporary files, caches,
logs and package databases, and one that sets an entrypoint, a lifecycle command or a container
setting. The devices a Feature has drivers of are customizations.mica.drivers in its
devcontainer-feature.json, each naming one of --service by its program's base name; those of a
Feature it dependsOn are not taken. Beside them, customizations.mica.restart gives a service, by the
same name, what is done when it ends: no, on-failure or always. Without it a driver's is always and
any other's no. A Feature that is an agent engine says so by customizations.mica.engine, and a plugin
that installs one is an engine: no copy is made of a workspace that has it. The builder VM is deleted
at the end. It reaches the internet through an egress gateway of the build's own, which a Feature that
downloads needs: --egress-control names the control socket of a sluice that serves nothing else, never
a cluster node's, and --egress-listen the address the node's micad sends its VMs to
(network.gateway.address). Without them it reaches nothing. The base needs GNU find, tar and
coreutils; the EROFS is made here with --mkfs-erofs, the converter's pinned mkfs.erofs where make
built it.`

// pluginBuild is mica plugin build.
func pluginBuild(fs *pflag.FlagSet) runner {
	var bases, options, services, listens list
	fs.Var(&bases, "base", "a base image, repository@sha256:<digest>, repeatable: one plugin is built on each")
	fs.Var(&options, "option", "<id>=<value>, an option of the Feature, repeatable")
	fs.Var(&services, "service", "a service the plugin starts, repeatable")
	fs.Var(&listens, "listen", "tcp:<port> or unix:<path>, an address the plugin's services listen on, which a template snapshot waits for, repeatable")
	output := fs.String("output", "", "the OCI image layout directory the plugins are added to")
	socket := fs.String("runtime", "", "the runtime API socket of the micad the builder VM runs on, such as /run/mica/light/micad.sock")
	egressControl := fs.String("egress-control", "", "the control socket of an egress gateway of the build's own, which the builder VM reaches the internet through; empty, it reaches nothing")
	egressListen := fs.String("egress-listen", "", "the IPv4 address that gateway listens on, which the micad's network.gateway.address names")
	mkfs := fs.String("mkfs-erofs", "mkfs.erofs", "the mkfs.erofs program")
	cpu := fs.Uint32("cpu", 2, "the builder VM's vCPUs")
	memory := fs.Uint64("memory-bytes", 4<<30, "the builder VM's memory")
	disk := fs.Uint64("root-disk-bytes", 16<<30, "the builder VM's root disk")
	nested := fs.Bool("nested-virtualization", false, "the plugin needs nested virtualization")
	gpu := fs.Bool("gpu", false, "the plugin needs a GPU")
	minMemory := fs.Uint64("min-memory-bytes", 0, "the least memory a workspace using the plugin needs")
	return func(args []string, stdout, stderr io.Writer) error {
		if err := positional(args, 1); err != nil {
			return err
		}
		if err := require(fs, "base", "output", "runtime"); err != nil {
			return err
		}
		for _, b := range bases {
			if !baseImage.MatchString(b) {
				return fmt.Errorf("--base %q is not repository@sha256:<64 hex digits>", b)
			}
		}
		for _, l := range listens {
			if !libplugin.ValidListen(l) {
				return fmt.Errorf("--listen %q is not tcp:<port> or unix:<absolute path>", l)
			}
		}
		gateway, err := buildGateway(*egressControl, *egressListen)
		if err != nil {
			return err
		}
		given := map[string]string{}
		for _, o := range options {
			k, v, ok := strings.Cut(o, "=")
			if !ok || k == "" {
				return fmt.Errorf("--option %q is not <id>=<value>", o)
			}
			given[k] = v
		}
		ctx, cancel := context.WithTimeout(context.Background(), pluginTimeout)
		defer cancel()
		dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
		conn, err := runtimeapi.Dial(dctx, *socket)
		dcancel()
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		root, err := readFeature(ctx, args[0])
		if err != nil {
			return err
		}
		steps, err := plugin.Resolve(ctx, root, given, plugin.FetchFeature)
		if err != nil {
			return err
		}
		b := plugin.Builder{API: &plugin.Runtime{Client: v1alpha2.NewRuntimeServiceClient(conn), Gateway: gateway}, CPU: *cpu, MemoryBytes: *memory, RootDiskBytes: *disk, Progress: stderr}
		descs, err := plugin.Build(ctx, b, steps, plugin.Options{
			Bases: bases, Layout: *output, Mkfs: *mkfs, Services: services, Listens: listens,
			Requires: libplugin.Requirements{NestedVirtualization: *nested, GPU: *gpu, MemoryBytes: *minMemory},
		})
		for _, d := range descs {
			_, _ = fmt.Fprintf(stdout, "%s %s\n", d.Annotations["org.opencontainers.image.ref.name"], d.Digest)
		}
		return err
	}
}

// buildGateway is the gateway the flags name, nil where they name none.
func buildGateway(control, listen string) (*plugin.Gateway, error) {
	if control == "" && listen == "" {
		return nil, nil
	}
	if !filepath.IsAbs(control) {
		return nil, fmt.Errorf("--egress-control %q is not an absolute path, and --egress-listen needs it", control)
	}
	at, err := netip.ParseAddr(listen)
	if err != nil || !at.Is4() {
		return nil, fmt.Errorf("--egress-listen %q is not an IPv4 address, and --egress-control needs it", listen)
	}
	return &plugin.Gateway{API: egressapi.NewClient(control), Listen: at}, nil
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

const pluginPushLong = `push copies every tagged plugin of the OCI image layout <layout>, as plugin build wrote it, to
<repository> under the same tags, with the credentials of the Docker configuration (docker login).
With --sign-key, an unencrypted PEM ECDSA P-256 private key, the kind cosign makes, it also pushes a cosign
signature of each manifest, a Sigstore bundle referring to it, which a TrustPolicy trusting the
public key verifies (ADR 0149 item 3). Without it the plugins are unsigned; cosign sign can sign
them afterwards. A blob over --chunk-bytes, 50 MiB by default, is uploaded in chunks of that size,
so no request body exceeds it: a registry behind Cloudflare refuses a body over 100 MB, so a
--chunk-bytes over 100000000 is refused.`

// pluginPush is mica plugin push.
func pluginPush(fs *pflag.FlagSet) runner {
	keyFile := fs.String("sign-key", "", "a PEM private key to sign each plugin with")
	chunk := fs.Int64("chunk-bytes", plugin.DefaultChunkBytes, "the largest request body sent: a larger blob is uploaded in chunks of it")
	return func(args []string, stdout, _ io.Writer) error {
		if err := positional(args, 2); err != nil {
			return err
		}
		var key *plugin.Key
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
		target, err := plugin.NewChunked(repo, *chunk)
		if err != nil {
			return fmt.Errorf("--chunk-bytes: %w", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), pluginTimeout)
		defer cancel()
		pushed, err := plugin.Push(ctx, args[0], target, key)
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
