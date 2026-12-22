package signature_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/tooling/packages/internal/sign"
	"github.com/garamsh/mica/tooling/packages/internal/signature"
	"github.com/garamsh/mica/tooling/packages/internal/standin"
)

const tag = "v0.1.0-rc.1"

// signed is a release of stand-in packages signed once by signer, a throwaway key, for every test,
// which each test copies; other is a second throwaway key.
var (
	signed        string
	signer, other standin.Key
)

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	dir, err := os.MkdirTemp("", "mica-signature-test-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	if signer, err = standin.NewKey("signer", "ed25519", "throwaway signer"); err != nil {
		return 0, err
	}
	defer signer.Close()
	if other, err = standin.NewKey("other", "ed25519", "throwaway other"); err != nil {
		return 0, err
	}
	defer other.Close()
	signed = filepath.Join(dir, "release")
	if err := standin.Release(tag, signed); err != nil {
		return 0, err
	}
	res, err := sign.Release{Dir: signed, Tag: tag, Key: signer.Secret, Passphrase: signer.Passphrase, Time: time.Now()}.Release()
	if err != nil {
		return 0, fmt.Errorf("sign the stand-in release: %w: %s", err, strings.Join(res.Lines, "\n"))
	}
	return m.Run(), nil
}

// release copies the signed release into a directory of the test's own.
func release(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "release")
	out, err := exec.Command("cp", "-a", signed, dir).CombinedOutput()
	require.NoError(t, err, "%s", out)
	return dir
}

func publicKey(t *testing.T, k standin.Key) []byte {
	t.Helper()
	b, err := k.GPG(nil, "--armor", "--export", k.Fingerprint)
	require.NoError(t, err)
	return b
}

// resign writes SHA256SUMS again over dir and signs it with k, as one holding k would after
// changing a file, so that only the check of that file's own signature can refuse it.
func resign(t *testing.T, dir string, k standin.Key) {
	t.Helper()
	require.NoError(t, signature.WriteSums(dir))
	_, err := k.GPG(nil, "--armor", "--detach-sign", "--output", filepath.Join(dir, signature.SumsSignature), filepath.Join(dir, signature.Sums))
	require.NoError(t, err)
}

// one returns the path of the package mica's one file of dir that ends with suffix: its name goes
// on with the version, where that of mica-guest and the others goes on with a letter.
func one(t *testing.T, dir, suffix string) string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "mica[_\\-][0-9]*"+suffix))
	require.NoError(t, err)
	require.Len(t, m, 1, "mica's %s file", suffix)
	return m[0]
}

// edit rewrites the file at path with change.
func edit(t *testing.T, path string, change func([]byte) []byte) {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	changed := change(bytes.Clone(b))
	require.NotEqual(t, b, changed, "the change changed %s", filepath.Base(path))
	require.NoError(t, os.WriteFile(path, changed, 0o644))
}

// rpmsign runs rpmsign with k's GNUPGHOME and passphrase.
func rpmsign(t *testing.T, k standin.Key, args ...string) {
	t.Helper()
	pass := filepath.Join(k.Home, "passphrase")
	require.NoError(t, os.WriteFile(pass, []byte(k.Passphrase), 0o600))
	cmd := exec.Command("rpmsign", append([]string{"--define", "_gpg_name " + k.Fingerprint, "--define", "_gpg_path " + k.Home,
		"--define", "_gpg_sign_cmd_extra_args --batch --pinentry-mode loopback --passphrase-file " + pass}, args...)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestRelease_AcceptsTheReleaseSignedByTheKeyAndNoOtherKey(t *testing.T) {
	dir := release(t)
	lines, err := signature.Release(dir, publicKey(t, signer))
	require.NoError(t, err)
	// SHA256SUMS.asc, then each of the 6 .rpm files and 6 Arch packages.
	require.Len(t, lines, 13)
	require.Contains(t, lines[0], signer.Fingerprint)

	_, err = signature.Release(dir, publicKey(t, other))
	require.ErrorContains(t, err, "SHA256SUMS.asc is not a good signature of SHA256SUMS by "+other.Fingerprint)
}

func TestRelease_RefusesAFileChangedOrSignedOtherwiseAfterSigning(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, dir string)
		// resign signs SHA256SUMS again with the right key after the change, so that the refusal
		// comes from the changed file's own signature and not from SHA256SUMS.
		resign bool
		want   string
	}{
		{"a .deb changed", func(t *testing.T, dir string) {
			edit(t, one(t, dir, ".deb"), func(b []byte) []byte { return append(b, 0) })
		}, false, "has the SHA-256"},
		{"an .rpm's payload changed", func(t *testing.T, dir string) {
			edit(t, one(t, dir, ".rpm"), func(b []byte) []byte { b[len(b)-1] ^= 0xff; return b })
		}, true, "the payload's SHA-256"},
		{"an .rpm's header changed", func(t *testing.T, dir string) {
			edit(t, one(t, dir, ".rpm"), func(b []byte) []byte {
				return bytes.Replace(b, []byte("LicenseRef-Proprietary"), []byte("LicenseRef-Proprietarz"), 1)
			})
		}, true, "the header signature is not a good one"},
		{"an .rpm signed by another key", func(t *testing.T, dir string) {
			rpm := one(t, dir, ".rpm")
			rpmsign(t, other, "--delsign", rpm)
			rpmsign(t, other, "--addsign", rpm)
		}, true, "the header signature is not a good one"},
		{"an .rpm with no signature", func(t *testing.T, dir string) {
			rpmsign(t, other, "--delsign", one(t, dir, ".rpm"))
		}, true, "no header signature"},
		{"an Arch package changed", func(t *testing.T, dir string) {
			edit(t, one(t, dir, ".pkg.tar.zst"), func(b []byte) []byte { return append(b, 0) })
		}, true, ".pkg.tar.zst.sig is not a good signature"},
		{"an Arch package's .sig by another key", func(t *testing.T, dir string) {
			pkg := one(t, dir, ".pkg.tar.zst")
			_, err := other.GPG(nil, "--detach-sign", "--output", pkg+".sig", pkg)
			require.NoError(t, err)
		}, true, ".pkg.tar.zst.sig is not a good signature"},
		{"an Arch package's .sig gone", func(t *testing.T, dir string) {
			require.NoError(t, os.Remove(one(t, dir, ".pkg.tar.zst")+".sig"))
		}, true, ".pkg.tar.zst.sig is not listed in SHA256SUMS"},
		{"mica.asc another key", func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, signature.PublicKey), publicKey(t, other), 0o644))
		}, true, "mica.asc is not the key"},
		{"SHA256SUMS.asc by another key", func(t *testing.T, dir string) {
			resign(t, dir, other)
		}, false, "SHA256SUMS.asc is not a good signature"},
		{"a file SHA256SUMS does not list", func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "extra"), []byte("x"), 0o644))
		}, false, "extra is in"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := release(t)
			tt.change(t, dir)
			if tt.resign {
				resign(t, dir, signer)
			}
			_, err := signature.Release(dir, publicKey(t, signer))
			require.ErrorContains(t, err, tt.want)
		})
	}

	// The control: SHA256SUMS written and signed again by the key, with no file changed, is
	// accepted, so each refusal above is the changed file's.
	dir := release(t)
	resign(t, dir, signer)
	_, err := signature.Release(dir, publicKey(t, signer))
	require.NoError(t, err)
}
