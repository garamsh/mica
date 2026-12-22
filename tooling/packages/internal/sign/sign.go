// Package sign signs the package files of a release (ADR 0106) with the project's OpenPGP key, by
// each format's own tool: rpmsign puts a header signature in each .rpm, and gpg writes each Arch
// package's detached <file>.sig, which pacman -U reads, and SHA256SUMS.asc, the armored detached
// signature of SHA256SUMS, which covers the .deb files and every other asset. It writes the public
// key as mica.asc and SHA256SUMS again over every file, then checks each signature with the public
// key alone, in three ways: signature.Release, as mica-pkgcheck -signed-by checks it; rpmkeys
// --checksig against an rpm database that imported only that key; and gpgv against a keyring of
// only that key.
//
// The key is imported into a GNUPGHOME of its own, removed when Release returns, and nothing here
// makes a key. Every signature is dated at one time, the later of the time it is given (the
// release's commit) and the signing key's creation, so a second run over the same build with the
// same key writes the same bytes, which the release workflow's comparison with a published release
// needs; Release signs SHA256SUMS twice and fails if the two signatures differ.
package sign

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/garamsh/mica/tooling/packages/internal/pkgfile"
	"github.com/garamsh/mica/tooling/packages/internal/signature"
)

// Tools are the programs Release runs.
var Tools = []string{"gpg", "gpgv", "gpgconf", "rpmsign", "rpmkeys"}

// Release is one release's assets to sign and the key to sign them with.
type Release struct {
	// Dir holds the assets make release wrote and their SHA256SUMS, and nothing else.
	Dir string
	// Tag is the release's tag; one with a "-" in it is a pre-release.
	Tag string
	// Key is the armored OpenPGP secret key, and Passphrase its passphrase, empty for none.
	Key        string
	Passphrase string
	// Time is the earliest time a signature is dated at: the time of the release's commit.
	Time time.Time
}

// Result says what Release did.
type Result struct {
	// Signed is false when no key was given for a pre-release, which is left unsigned.
	Signed bool
	// Fingerprint is the primary key's fingerprint, in upper-case hex.
	Fingerprint string
	Lines       []string
}

// Release signs the package files and SHA256SUMS of r.Dir in place and checks every signature with
// the public key alone. With no key it signs nothing: a pre-release is left as it is, and a release
// that is not a pre-release is refused.
func (r Release) Release() (Result, error) {
	if r.Key == "" {
		if strings.Contains(r.Tag, "-") {
			return Result{Lines: []string{fmt.Sprintf("no signing key is given, so the package files of the pre-release %s are not signed; SHA256SUMS and its cosign signature cover them", r.Tag)}}, nil
		}
		return Result{}, fmt.Errorf("no signing key is given, and every package file of the release %s is signed with one (ADR 0106)", r.Tag)
	}
	for _, t := range Tools {
		if _, err := exec.LookPath(t); err != nil {
			return Result{}, fmt.Errorf("%s is not installed", t)
		}
	}
	sums, err := signature.CheckSums(r.Dir)
	if err != nil {
		return Result{}, fmt.Errorf("%s is not as make release wrote it: %w", r.Dir, err)
	}
	var rpms, archs []string
	for _, s := range sums {
		switch {
		case strings.HasSuffix(s.Name, ".rpm"):
			rpms = append(rpms, filepath.Join(r.Dir, s.Name))
		case strings.HasSuffix(s.Name, pkgfile.ArchExt):
			archs = append(archs, filepath.Join(r.Dir, s.Name))
		}
	}
	if len(rpms) == 0 || len(archs) == 0 {
		return Result{}, fmt.Errorf("%s holds %d .rpm and %d Arch package file(s); both are needed", r.Dir, len(rpms), len(archs))
	}

	// The agent's socket is named under GNUPGHOME, so it is a short path of its own.
	home, err := os.MkdirTemp("", "mica-sign-")
	if err != nil {
		return Result{}, err
	}
	g := gnupg{home: home}
	defer g.close()
	pass := filepath.Join(home, "passphrase")
	if err := os.WriteFile(pass, []byte(r.Passphrase), 0o600); err != nil {
		return Result{}, err
	}
	if _, err := g.run([]byte(r.Key), "gpg", "--batch", "--quiet", "--import"); err != nil {
		return Result{}, fmt.Errorf("import the signing key: %w", err)
	}
	colons, err := g.run(nil, "gpg", "--batch", "--with-colons", "--fixed-list-mode", "--list-secret-keys")
	if err != nil {
		return Result{}, err
	}
	primary, signer, err := signingKey(string(colons))
	if err != nil {
		return Result{}, err
	}
	at := max(r.Time.Unix(), signer.created)
	if signer.expires != 0 && at >= signer.expires {
		return Result{}, fmt.Errorf("the signing key %s expired at %s, before the signature time %s", signer.fpr, time.Unix(signer.expires, 0).UTC(), time.Unix(at, 0).UTC())
	}
	faked := strconv.FormatInt(at, 10) + "!"
	gpgSign := []string{"gpg", "--batch", "--yes", "--quiet", "--pinentry-mode", "loopback", "--passphrase-file", pass,
		"--faked-system-time", faked, "--digest-algo", "SHA512", "--local-user", signer.fpr + "!"}
	res := Result{Signed: true, Fingerprint: primary, Lines: []string{
		fmt.Sprintf("signing with the key %s, its signing key %s, every signature dated %s", primary, signer.fpr, time.Unix(at, 0).UTC().Format(time.RFC3339)),
	}}

	args := []string{"--addsign",
		"--define", "_gpg_name " + signer.fpr + "!",
		"--define", "_gpg_path " + home,
		"--define", "_gpg_digest_algo sha512",
		"--define", "_gpg_sign_cmd_extra_args --batch --quiet --pinentry-mode loopback --passphrase-file " + pass + " --faked-system-time " + faked}
	if _, err := g.run(nil, "rpmsign", append(args, rpms...)...); err != nil {
		return Result{}, fmt.Errorf("rpmsign: %w", err)
	}
	for _, a := range archs {
		if _, err := g.run(nil, gpgSign[0], append(gpgSign[1:], "--detach-sign", "--output", a+signature.ArchSignatureExt, a)...); err != nil {
			return Result{}, fmt.Errorf("sign %s: %w", filepath.Base(a), err)
		}
	}
	pub, err := g.run(nil, "gpg", "--batch", "--armor", "--export-options", "export-minimal", "--export", primary)
	if err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(filepath.Join(r.Dir, signature.PublicKey), pub, 0o644); err != nil {
		return Result{}, err
	}
	if err := signature.WriteSums(r.Dir); err != nil {
		return Result{}, err
	}
	sumsPath := filepath.Join(r.Dir, signature.Sums)
	asc := filepath.Join(r.Dir, signature.SumsSignature)
	again := filepath.Join(home, "again.asc")
	for _, out := range []string{asc, again} {
		if _, err := g.run(nil, gpgSign[0], append(gpgSign[1:], "--armor", "--detach-sign", "--output", out, sumsPath)...); err != nil {
			return Result{}, fmt.Errorf("sign %s: %w", signature.Sums, err)
		}
	}
	first, err := os.ReadFile(asc)
	if err != nil {
		return Result{}, err
	}
	second, err := os.ReadFile(again)
	if err != nil {
		return Result{}, err
	}
	if !bytes.Equal(first, second) {
		return Result{}, fmt.Errorf("the key %s signed %s twice at one time and the signatures differ, so a second run of the release could not repeat the published one (ADR 0106)", signer.fpr, signature.Sums)
	}

	lines, err := signature.Release(r.Dir, pub)
	if err != nil {
		return Result{}, fmt.Errorf("the signatures, checked with %s alone: %w", signature.PublicKey, err)
	}
	if err := checkWithTools(home, r.Dir, rpms, archs); err != nil {
		return Result{}, err
	}
	res.Lines = append(res.Lines, lines...)
	res.Lines = append(res.Lines, fmt.Sprintf("%d .rpm and %d Arch package file(s) and %s in %s signed by %s, checked with %s alone by this tool, rpmkeys and gpgv",
		len(rpms), len(archs), signature.Sums, r.Dir, primary, signature.PublicKey))
	return res, nil
}

// key is one key of gpg's --with-colons listing.
type key struct {
	fpr              string
	created, expires int64
}

// signingKey reads gpg's --with-colons listing of one secret key and returns its primary key's
// fingerprint and the key gpg signs with: of the primary key and its subkeys, the newest that can
// sign and is neither expired, revoked nor disabled.
func signingKey(colons string) (string, key, error) {
	// Each sec or ssb line is followed by the fpr line of its fingerprint.
	type record struct {
		fields []string
		fpr    string
	}
	var records []*record
	for line := range strings.SplitSeq(colons, "\n") {
		f := strings.Split(line, ":")
		switch f[0] {
		case "sec", "ssb":
			if len(f) < 12 {
				return "", key{}, fmt.Errorf("gpg listed a key in a line of %d field(s)", len(f))
			}
			records = append(records, &record{fields: f})
		case "fpr":
			if n := len(records); n > 0 && records[n-1].fpr == "" && len(f) > 9 {
				records[n-1].fpr = f[9]
			}
		}
	}
	var primaries []string
	var signers []key
	for _, r := range records {
		f := r.fields
		if f[0] == "sec" {
			primaries = append(primaries, r.fpr)
		}
		if !strings.Contains(f[11], "s") || strings.ContainsAny(f[1], "erdi") {
			continue
		}
		k := key{fpr: r.fpr}
		var err error
		if k.created, err = strconv.ParseInt(f[5], 10, 64); err != nil {
			return "", key{}, fmt.Errorf("gpg listed the key %s as created %q", r.fpr, f[5])
		}
		if f[6] != "" {
			if k.expires, err = strconv.ParseInt(f[6], 10, 64); err != nil {
				return "", key{}, fmt.Errorf("gpg listed the key %s as expiring %q", r.fpr, f[6])
			}
		}
		signers = append(signers, k)
	}
	if len(primaries) != 1 {
		return "", key{}, fmt.Errorf("the signing key holds %d secret key(s), not one", len(primaries))
	}
	if len(signers) == 0 {
		return "", key{}, fmt.Errorf("the key %s has no key that can sign", primaries[0])
	}
	newest := slices.MaxFunc(signers, func(a, b key) int { return cmp.Compare(a.created, b.created) })
	return primaries[0], newest, nil
}

// checkWithTools checks the signatures with the tools a host checks them with, given only the
// public key: rpmkeys against an rpm database that imported mica.asc and nothing else, and gpgv
// against a keyring of mica.asc alone.
func checkWithTools(home, dir string, rpms, archs []string) error {
	check, err := os.MkdirTemp("", "mica-sign-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(check)
	pub := filepath.Join(dir, signature.PublicKey)
	db := filepath.Join(check, "rpmdb")
	if err := os.Mkdir(db, 0o700); err != nil {
		return err
	}
	g := gnupg{home: home}
	if _, err := g.run(nil, "rpmkeys", "--dbpath", db, "--import", pub); err != nil {
		return fmt.Errorf("rpmkeys --import %s: %w", signature.PublicKey, err)
	}
	for _, f := range rpms {
		// An .rpm with no signature passes --checksig as "digests OK", so the line must name the
		// signatures too.
		out, err := g.run(nil, "rpmkeys", "--dbpath", db, "--checksig", f)
		if want := f + ": digests signatures OK\n"; err != nil || string(out) != want {
			return fmt.Errorf("rpmkeys --checksig %s: %q, %v", filepath.Base(f), out, err)
		}
	}
	armored, err := os.ReadFile(pub)
	if err != nil {
		return err
	}
	keyring, err := g.run(armored, "gpg", "--batch", "--dearmor")
	if err != nil {
		return err
	}
	ring := filepath.Join(check, "mica.gpg")
	if err := os.WriteFile(ring, keyring, 0o600); err != nil {
		return err
	}
	pairs := [][2]string{{filepath.Join(dir, signature.SumsSignature), filepath.Join(dir, signature.Sums)}}
	for _, a := range archs {
		pairs = append(pairs, [2]string{a + signature.ArchSignatureExt, a})
	}
	for _, p := range pairs {
		if _, err := g.run(nil, "gpgv", "--quiet", "--keyring", ring, p[0], p[1]); err != nil {
			return fmt.Errorf("gpgv %s: %w", filepath.Base(p[0]), err)
		}
	}
	return nil
}

// gnupg runs the tools with GNUPGHOME set to home.
type gnupg struct{ home string }

// run runs name with args and stdin, and returns its standard output; an error carries what it
// wrote to standard error.
func (g gnupg) run(stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "GNUPGHOME="+g.home, "LC_ALL=C")
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// close stops the agent gpg started for home and removes home with the key in it.
func (g gnupg) close() {
	_, _ = g.run(nil, "gpgconf", "--kill", "gpg-agent")
	_ = os.RemoveAll(g.home)
}
