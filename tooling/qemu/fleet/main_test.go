//go:build qemu_real

// Package fleet runs the fleet scenarios on package hosts: each host is a VM of the pinned Debian 13
// cloud image (tooling/debian/fetch.sh) that installs the packages `make packages` builds (ADR 0080)
// with cloud-init, and the harness then configures the daemons over SSH the way an operator does
// with the install guide (docs/operations/install.md). No host boots the naru image (naru ADR 0142).
// It needs /dev/kvm with nested virtualization, qemu-system-x86_64, qemu-img and mkfs.ext4;
// `make test-fleet` sets its environment.
package fleet_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/garamsh/mvmd/tooling/qemu/internal/distro"
	"github.com/garamsh/mvmd/tooling/qemu/internal/fixture"
	"github.com/garamsh/mvmd/tooling/qemu/internal/mvmctl"
)

// bootTimeout bounds every wait of a scenario: a host's first boot with the package install, and
// each condition a scenario polls.
const bootTimeout = 5 * time.Minute

// packages are the packages every host installs: the seven of ADR 0080, the Firecracker of ADR
// 0090, which mvmd depends on, and sluice, the egress gateway mvm-hostd depends on, at the release
// mvmd pins, from MVM_SLUICE_PACKAGES_DIR (ADR 0151). Their units are not enabled at install, so a
// host runs only what the harness enables for its role.
var packages = []string{"mvmctl", "mvm-guest", "mvmd", "mvm-hostd", "mvm-signer", "mvm-orchd", "mvm-proxy", "mvm-vmm-firecracker", "sluice"}

// debianPackages are the packages of the Debian archive the image lacks and mvm-hostd needs (nft), which
// tooling/debian/fetch.sh fetches and the hosts install with the mvmd packages: the harness network has
// no route to a mirror.
var debianPackages = []string{"libjansson4", "libnftables1", "nftables"}

// clientPackages are the packages of the Debian archive the clients image is made of: curl and git
// with the libraries they load, which tooling/debian/fetch.sh fetches as DEBIAN_CLIENT_DEBS. No host
// installs them.
var clientPackages = []string{
	"curl", "gcc-14-base", "git", "libbrotli1", "libc6", "libcom-err2", "libcurl3t64-gnutls", "libcurl4t64", "libdb5.3t64",
	"libexpat1", "libffi8", "libgcc-s1", "libgmp10", "libgnutls30t64", "libgssapi-krb5-2", "libhogweed6t64", "libidn2-0",
	"libk5crypto3", "libkeyutils1", "libkrb5-3", "libkrb5support0", "libldap2", "libnettle8t64", "libnghttp2-14", "libnghttp3-9",
	"libngtcp2-16", "libngtcp2-crypto-gnutls8", "libp11-kit0", "libpcre2-8-0", "libpsl5t64", "librtmp1", "libsasl2-2",
	"libsasl2-modules-db", "libssh2-1t64", "libssl3t64", "libtasn1-6", "libunistring5", "libzstd1", "openssl-provider-legacy", "zlib1g",
}

// The run's inputs, which TestMain stages once.
var (
	// tool is mvmctl built from the checkout, the operator's on the test host.
	tool mvmctl.Tool
	// image is the image the microVMs run, from the registry every host serves at fixture.RegistryAddr.
	image fixture.Image
	// clientsImage is image over the files of clientPackages, from the same registry: a microVM of it
	// runs curl and git as Debian ships them.
	clientsImage fixture.Image
	// inputsDisk is the disk every host attaches read-only at distro.InputsMount: debs/, bin/ and
	// registry/.
	inputsDisk string
	// debian is the pinned Debian image every host's root disk is backed by.
	debian string
	// firecrackerSHA256 is the pinned Firecracker's digest, which the mvm-vmm-firecracker package
	// installs and names in its vmm.json, and the host profiles name.
	firecrackerSHA256 string
	// sshKey is the test host's key, which every host authorises for root.
	sshKey ed25519.PrivateKey
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "mvm-fleet-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := stage(dir); err != nil {
		fmt.Fprintln(os.Stderr, "stage the fleet's inputs: "+err.Error())
		return 1
	}
	return m.Run()
}

// stage checks the environment `make test-fleet` sets, builds mvmctl and the test programs, and
// writes the inputs disk.
func stage(dir string) error {
	env := map[string]string{}
	for _, k := range []string{"MVM_ROOT", "MVM_PACKAGES_DIR", "MVM_SLUICE_PACKAGES_DIR", "MVM_DEBIAN_IMAGE", "MVM_DEBIAN_IMAGE_SHA256", "MVM_DEBIAN_DEBS_DIR", "MVMD_FIRECRACKER_SHA256"} {
		if env[k] = os.Getenv(k); env[k] == "" {
			return fmt.Errorf("%s is required; make test-fleet sets it", k)
		}
	}
	if err := checkSHA256(env["MVM_DEBIAN_IMAGE"], env["MVM_DEBIAN_IMAGE_SHA256"]); err != nil {
		return err
	}
	debian, firecrackerSHA256 = env["MVM_DEBIAN_IMAGE"], env["MVMD_FIRECRACKER_SHA256"]

	tool = mvmctl.Tool{Bin: filepath.Join(dir, "mvmctl")}
	if err := mvmctl.Build(env["MVM_ROOT"], tool.Bin); err != nil {
		return fmt.Errorf("build mvmctl: %w", err)
	}
	tree := filepath.Join(dir, "inputs")
	var clientDebs []string
	for _, name := range clientPackages {
		found, err := filepath.Glob(filepath.Join(env["MVM_DEBIAN_DEBS_DIR"], name+"_*_amd64.deb"))
		if err != nil {
			return err
		}
		if len(found) != 1 {
			return fmt.Errorf("%s holds %d packages of %s, not one: run tooling/debian/fetch.sh", env["MVM_DEBIAN_DEBS_DIR"], len(found), name)
		}
		clientDebs = append(clientDebs, found[0])
	}
	var err error
	if image, clientsImage, err = fixture.StageFleet(env["MVM_ROOT"], tree, clientDebs); err != nil {
		return err
	}
	debs := filepath.Join(tree, "debs")
	if err := os.MkdirAll(debs, 0o755); err != nil {
		return err
	}
	for _, name := range append(slices.Clone(packages), debianPackages...) {
		dir := env["MVM_PACKAGES_DIR"]
		switch {
		case slices.Contains(debianPackages, name):
			dir = env["MVM_DEBIAN_DEBS_DIR"]
		case name == "sluice":
			dir = env["MVM_SLUICE_PACKAGES_DIR"]
		}
		found, err := filepath.Glob(filepath.Join(dir, name+"_*_amd64.deb"))
		if err != nil {
			return err
		}
		if len(found) != 1 {
			return fmt.Errorf("%s holds %d packages of %s, not one: run make packages, and give the sluice release mvmd pins", dir, len(found), name)
		}
		if err := copyChecked(found[0], filepath.Join(debs, name+".deb"), "", 0o644); err != nil {
			return err
		}
	}
	inputsDisk = filepath.Join(dir, "inputs.img")
	if err := distro.InputsDisk(tree, inputsDisk); err != nil {
		return err
	}
	_, sshKey, err = ed25519.GenerateKey(rand.Reader)
	return err
}

// checkSHA256 refuses a file whose SHA-256 is not want.
func checkSHA256(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s has SHA-256 %s, not the pinned %s", path, got, want)
	}
	return nil
}

// copyChecked copies from to to with the mode, after checking its SHA-256 when sum is given.
func copyChecked(from, to, sum string, mode os.FileMode) error {
	if sum != "" {
		if err := checkSHA256(from, sum); err != nil {
			return err
		}
	}
	b, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, b, mode)
}

// authorizedKey is sshKey's public half in the authorized_keys form.
func authorizedKey(t *testing.T) string {
	pub, err := ssh.NewPublicKey(sshKey.Public())
	require.NoError(t, err)
	return string(ssh.MarshalAuthorizedKey(pub))
}

// eventually polls cond until it holds, failing the test when bootTimeout passes first.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, bootTimeout, time.Second, what)
}

// result is what a command printed and how it ended.
type result struct {
	Stdout, Stderr string
	Err            error
}

// nrun runs mvmctl on the test host.
func nrun(args ...string) result {
	r := tool.Run(args...)
	return result{Stdout: r.Stdout, Stderr: r.Stderr, Err: r.Err}
}
