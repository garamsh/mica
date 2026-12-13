package sign_test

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

	"github.com/garamsh/mvmd/tooling/packages/internal/sign"
	"github.com/garamsh/mvmd/tooling/packages/internal/signature"
	"github.com/garamsh/mvmd/tooling/packages/internal/standin"
)

const tag = "v0.1.0-rc.1"

// built is a release of stand-in packages, built once for every test, which each test copies.
var built string

func TestMain(m *testing.M) {
	for _, t := range sign.Tools {
		if _, err := exec.LookPath(t); err != nil {
			fmt.Fprintf(os.Stderr, "the signing tests need %s: %v\n", t, err)
			os.Exit(1)
		}
	}
	dir, err := os.MkdirTemp("", "mvm-sign-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	built = filepath.Join(dir, "release")
	if err := standin.Release(tag, built); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// release copies the built release into a directory of the test's own.
func release(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "release")
	out, err := exec.Command("cp", "-a", built, dir).CombinedOutput()
	require.NoError(t, err, "%s", out)
	return dir
}

func newKey(t *testing.T, name, algo string) standin.Key {
	t.Helper()
	k, err := standin.NewKey(name, algo, "throwaway "+name)
	require.NoError(t, err)
	t.Cleanup(k.Close)
	return k
}

// listing returns the names of dir's files.
func listing(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestRelease_SignsEveryPackageFileAndSHA256SUMSAndChecksThemWithThePublicKeyAlone(t *testing.T) {
	for _, algo := range []string{"ed25519", "rsa3072"} {
		t.Run(algo, func(t *testing.T) {
			k := newKey(t, "signer", algo)
			dir := release(t)
			before := listing(t, dir)

			res, err := sign.Release{Dir: dir, Tag: tag, Key: k.Secret, Passphrase: k.Passphrase, Time: time.Now()}.Release()
			require.NoError(t, err, "%s", strings.Join(res.Lines, "\n"))
			require.True(t, res.Signed)
			require.Equal(t, k.Fingerprint, res.Fingerprint)

			// What was added: a .sig beside each Arch package, the public key and SHA256SUMS.asc.
			var rpms, archs int
			want := map[string]bool{signature.PublicKey: true, signature.SumsSignature: true}
			for _, n := range before {
				want[n] = true
				switch {
				case strings.HasSuffix(n, ".rpm"):
					rpms++
				case strings.HasSuffix(n, ".pkg.tar.zst"):
					archs++
					want[n+".sig"] = true
				}
			}
			require.Equal(t, 10, rpms, "the stand-in release's .rpm files")
			require.Equal(t, 10, archs, "the stand-in release's Arch packages")
			require.ElementsMatch(t, keys(want), listing(t, dir))
			sums, err := signature.CheckSums(dir, signature.SumsSignature)
			require.NoError(t, err)
			require.Equal(t, len(want)-2, len(sums), "SHA256SUMS lists every file but itself and SHA256SUMS.asc")

			// mvmd.asc is the key's public half, and a host's own tools accept what it signed.
			pub, err := os.ReadFile(filepath.Join(dir, signature.PublicKey))
			require.NoError(t, err)
			shown, err := k.GPG(nil, "--show-keys", "--with-colons", filepath.Join(dir, signature.PublicKey))
			require.NoError(t, err)
			require.Contains(t, string(shown), ":"+k.Fingerprint+":")
			require.NotContains(t, string(pub), "PRIVATE KEY")
			db := filepath.Join(t.TempDir(), "rpmdb")
			require.NoError(t, os.Mkdir(db, 0o700))
			out, err := exec.Command("rpmkeys", "--dbpath", db, "--import", filepath.Join(dir, signature.PublicKey)).CombinedOutput()
			require.NoError(t, err, "%s", out)
			for _, s := range sums {
				if strings.HasSuffix(s.Name, ".rpm") {
					out, err := exec.Command("rpmkeys", "--dbpath", db, "--checksig", filepath.Join(dir, s.Name)).CombinedOutput()
					require.NoError(t, err, "%s", out)
					require.Contains(t, string(out), "digests signatures OK")
				}
			}
			lines, err := signature.Release(dir, pub)
			require.NoError(t, err)
			require.Len(t, lines, 1+rpms+archs)
		})
	}
}

func keys(m map[string]bool) []string {
	var s []string
	for k := range m {
		s = append(s, k)
	}
	return s
}

func TestRelease_WritesTheSameBytesTwiceAndDatesNoSignatureBeforeTheKey(t *testing.T) {
	k := newKey(t, "signer", "ed25519")
	// The commit is older than the key, as a tag on an older commit is: the signatures are dated at
	// the key's creation, and a later run writes them again byte for byte.
	commit := time.Unix(1700000000, 0)
	var sums [][]byte
	for range 2 {
		dir := release(t)
		res, err := sign.Release{Dir: dir, Tag: tag, Key: k.Secret, Passphrase: k.Passphrase, Time: commit}.Release()
		require.NoError(t, err, "%s", strings.Join(res.Lines, "\n"))
		var all bytes.Buffer
		for _, n := range listing(t, dir) {
			b, err := os.ReadFile(filepath.Join(dir, n))
			require.NoError(t, err)
			fmt.Fprintf(&all, "%s %x\n", n, b)
		}
		sums = append(sums, all.Bytes())
	}
	require.Equal(t, sums[0], sums[1], "two runs over the same build with the same key")
}

func TestRelease_SignsNothingWithoutAKeyAndRefusesThatForARelease(t *testing.T) {
	dir := release(t)
	before := listing(t, dir)
	res, err := sign.Release{Dir: dir, Tag: tag, Time: time.Now()}.Release()
	require.NoError(t, err)
	require.False(t, res.Signed)
	require.Equal(t, before, listing(t, dir), "a pre-release without a key is left as make release wrote it")

	_, err = sign.Release{Dir: dir, Tag: "v0.1.0", Time: time.Now()}.Release()
	require.ErrorContains(t, err, "no signing key is given")
	require.Equal(t, before, listing(t, dir))

	// The control: the same release of v0.1.0, with a key, is signed.
	k := newKey(t, "signer", "ed25519")
	res, err = sign.Release{Dir: dir, Tag: "v0.1.0", Key: k.Secret, Passphrase: k.Passphrase, Time: time.Now()}.Release()
	require.NoError(t, err, "%s", strings.Join(res.Lines, "\n"))
	require.True(t, res.Signed)
}

func TestRelease_RefusesADirectoryThatIsNotWhatMakeReleaseWrote(t *testing.T) {
	k := newKey(t, "signer", "ed25519")
	tests := []struct {
		name   string
		change func(t *testing.T, dir string)
		want   string
	}{
		{"an asset changed since SHA256SUMS", func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "mvmd-"+tag+"-linux-amd64"), []byte("changed\n"), 0o755))
		}, "has the SHA-256"},
		{"already signed", func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, signature.SumsSignature), []byte("x"), 0o644))
		}, "not listed in SHA256SUMS"},
		{"the wrong passphrase", nil, "rpmsign"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := release(t)
			pass := k.Passphrase
			if tt.change != nil {
				tt.change(t, dir)
			} else {
				pass = "not it"
			}
			_, err := sign.Release{Dir: dir, Tag: tag, Key: k.Secret, Passphrase: pass, Time: time.Now()}.Release()
			require.ErrorContains(t, err, tt.want)
		})
	}
}
