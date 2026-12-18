// Package standin makes what the tests of tooling/packages read: the packages of a release, built
// by packaging/build.sh as make packages builds them but from stand-in programs, guest files and
// VMMs, the release directory make release writes around them, and throwaway OpenPGP keys made by
// gpg in a GNUPGHOME of their own. No real key is ever used.
package standin

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/garamsh/mvmd/tooling/packages/internal/signature"
)

// Inputs writes the stand-in programs, guest files and VMMs packaging/build.sh reads into in.
func Inputs(in string) error {
	files := map[string]string{}
	modes := map[string]os.FileMode{}
	for _, b := range []string{"mvmd", "mvmd-supervisor", "mvm-hostd", "mvm-signer", "mvm-orchd", "mvm-proxy", "mvmctl",
		"containerd-shim-mvmd-v2"} {
		files["bin/"+b], modes["bin/"+b] = "#!/bin/sh\necho "+b+"\n", 0o755
	}
	for _, g := range []string{"vmlinux", "kernel.config", "guest-initrd.cpio", "converter-initrd.cpio"} {
		files["guest/"+g] = "stand-in " + g + "\n"
	}
	for _, f := range []string{"firecracker/firecracker", "cloud_hypervisor/cloud-hypervisor"} {
		files["vmm/"+f], modes["vmm/"+f] = "#!/bin/sh\necho "+filepath.Base(f)+"\n", 0o755
	}
	for _, f := range []string{"firecracker/LICENSE", "firecracker/NOTICE", "firecracker/THIRD-PARTY",
		"cloud_hypervisor/Apache-2.0.txt", "cloud_hypervisor/BSD-3-Clause.txt"} {
		files["vmm/"+f] = "stand-in " + f + "\n"
	}
	files["vmm/firecracker/version"] = "v1.17.0\n"
	files["vmm/cloud_hypervisor/version"] = "v54.0\n"
	for name, content := range files {
		if err := Write(filepath.Join(in, name), content, max(modes[name], 0o644)); err != nil {
			return err
		}
	}
	return nil
}

// SluiceTag is the sluice release the stand-in packages pin, as make packages gives build.sh the
// one go.work selects.
const SluiceTag = "v0.1.0-dev.3"

// Build runs packaging/build.sh for version on the inputs in in, writing the packages to out, and
// returns what it printed.
func Build(version, in, out string) ([]byte, error) {
	cmd := exec.Command(script("build.sh"), version, in, out)
	cmd.Env = append(os.Environ(), "RELEASES_URL=https://releases.example/mvmd", "SLUICE_VERSION="+SluiceTag)
	return cmd.CombinedOutput()
}

// Release builds the packages of version from the stand-in inputs into dir, adds one asset that is
// not a package, as make release adds the programs, and writes SHA256SUMS over them all.
func Release(version, dir string) error {
	in, err := os.MkdirTemp("", "mvm-standin-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(in)
	if err := Inputs(in); err != nil {
		return err
	}
	if out, err := Build(version, in, dir); err != nil {
		return fmt.Errorf("build.sh: %w: %s", err, out)
	}
	if err := Write(filepath.Join(dir, "mvmd-"+version+"-linux-amd64"), "stand-in mvmd\n", 0o755); err != nil {
		return err
	}
	return signature.WriteSums(dir)
}

// Key is a throwaway OpenPGP key in a GNUPGHOME of its own.
type Key struct {
	Home       string
	Secret     string
	Passphrase string
	// Fingerprint is the primary key's, upper-case hex as gpg prints it.
	Fingerprint string
}

// NewKey makes a key of the algorithm gpg --quick-gen-key names (ed25519, rsa3072, ...) that can
// sign, with the passphrase, in a new GNUPGHOME under the system's temporary directory, whose short
// path fits gpg-agent's socket name. Close removes it.
func NewKey(name, algo, passphrase string) (Key, error) {
	home, err := os.MkdirTemp("", "mvm-key-")
	if err != nil {
		return Key{}, err
	}
	k := Key{Home: home, Passphrase: passphrase}
	if _, err := k.GPG(nil, "--quick-gen-key", name+" <"+name+"@example.invalid>", algo, "sign", "never"); err != nil {
		k.Close()
		return Key{}, err
	}
	colons, err := k.GPG(nil, "--with-colons", "--list-secret-keys")
	if err != nil {
		k.Close()
		return Key{}, err
	}
	for line := range strings.SplitSeq(string(colons), "\n") {
		if f := strings.Split(line, ":"); f[0] == "fpr" && len(f) > 9 {
			k.Fingerprint = f[9]
			break
		}
	}
	secret, err := k.GPG(nil, "--armor", "--export-secret-keys", k.Fingerprint)
	if err != nil {
		k.Close()
		return Key{}, err
	}
	k.Secret = string(secret)
	return k, nil
}

// GPG runs gpg in the key's GNUPGHOME, unattended and with the key's passphrase, and returns what
// it wrote to standard output.
func (k Key) GPG(stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("gpg", append([]string{"--batch", "--yes", "--pinentry-mode", "loopback", "--passphrase", k.Passphrase}, args...)...)
	cmd.Env = append(os.Environ(), "GNUPGHOME="+k.Home)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("gpg %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return out, nil
}

// Close stops the key's agent and removes its GNUPGHOME.
func (k Key) Close() {
	cmd := exec.Command("gpgconf", "--kill", "gpg-agent")
	cmd.Env = append(os.Environ(), "GNUPGHOME="+k.Home)
	_ = cmd.Run()
	_ = os.RemoveAll(k.Home)
}

// Write writes content to name with mode, making its directory.
func Write(name, content string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	return os.WriteFile(name, []byte(content), mode)
}

// script returns the path of packaging/<name> in this checkout.
func script(name string) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "../../../../packaging", name)
}
