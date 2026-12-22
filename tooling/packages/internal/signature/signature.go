// Package signature reads and checks the OpenPGP signatures of a release's files (ADR 0106) against
// a public key, as a user checks them: SHA256SUMS.asc over SHA256SUMS, every file against
// SHA256SUMS, each .rpm's header signature and the payload digest its header records, and each Arch
// package's detached .sig. It needs neither gpg, rpm nor pacman on the machine.
package signature

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/garamsh/mica/tooling/packages/internal/pkgfile"
)

// The files a signed release carries beside its assets. SHA256SUMS lists every asset with its
// SHA-256, the .sig files and the public key among them; SHA256SUMS.asc signs it, and cosign's
// bundle, which the release workflow adds when it publishes, signs it too.
const (
	Sums          = "SHA256SUMS"
	SumsSignature = "SHA256SUMS.asc"
	SumsCosign    = "SHA256SUMS.sigstore.json"
	PublicKey     = "mica.asc"
	// ArchSignatureExt ends the detached signature pacman -U reads beside an Arch package.
	ArchSignatureExt = ".sig"
)

// Sum is one line of SHA256SUMS.
type Sum struct {
	Name   string
	SHA256 string
}

// ReadSums reads the SHA256SUMS at name, whose lines are sha256sum's: the hex digest, two spaces
// (or a space and the binary-mode "*") and the file's name.
func ReadSums(name string) ([]Sum, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	var sums []Sum
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for n := 1; sc.Scan(); n++ {
		digest, file, ok := strings.Cut(sc.Text(), " ")
		file = strings.TrimPrefix(strings.TrimPrefix(file, " "), "*")
		if raw, err := hex.DecodeString(digest); !ok || err != nil || len(raw) != sha256.Size || file == "" {
			return nil, fmt.Errorf("%s:%d is not a SHA-256 line", name, n)
		}
		if file != filepath.Base(file) {
			return nil, fmt.Errorf("%s:%d names %q, which is not a file of its directory", name, n, file)
		}
		if seen[file] {
			return nil, fmt.Errorf("%s:%d lists %s a second time", name, n, file)
		}
		seen[file] = true
		sums = append(sums, Sum{Name: file, SHA256: digest})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(sums) == 0 {
		return nil, fmt.Errorf("%s lists no file", name)
	}
	return sums, nil
}

// FileSHA256 returns the hex SHA-256 of the file at name.
func FileSHA256(name string) (string, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return "", err
	}
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:]), nil
}

// WriteSums writes SHA256SUMS of dir as sha256sum writes it, over every file of dir but SHA256SUMS
// and its signatures, in the order of their names' bytes.
func WriteSums(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, e := range entries {
		switch n := e.Name(); n {
		case Sums, SumsSignature, SumsCosign:
		default:
			d, err := FileSHA256(filepath.Join(dir, n))
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, "%s  %s\n", d, n)
		}
	}
	return os.WriteFile(filepath.Join(dir, Sums), []byte(b.String()), 0o644)
}

// CheckSums checks dir against its SHA256SUMS: every file it lists exists with that SHA-256, and
// every file of dir is listed but SHA256SUMS itself and the names in unlisted. It returns the list.
func CheckSums(dir string, unlisted ...string) ([]Sum, error) {
	sums, err := ReadSums(filepath.Join(dir, Sums))
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	listed := map[string]bool{}
	var errs []error
	for _, s := range sums {
		listed[s.Name] = true
		got, err := FileSHA256(filepath.Join(dir, s.Name))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s is listed in %s and cannot be read: %w", s.Name, Sums, err))
			continue
		}
		if got != s.SHA256 {
			errs = append(errs, fmt.Errorf("%s has the SHA-256 %s, and %s lists %s", s.Name, got, Sums, s.SHA256))
		}
	}
	for _, e := range entries {
		if n := e.Name(); !listed[n] && n != Sums && !slices.Contains(unlisted, n) {
			errs = append(errs, fmt.Errorf("%s is in %s and not listed in %s", n, dir, Sums))
		}
	}
	return sums, errors.Join(errs...)
}

// Release checks the signed release in dir with the armored public key alone and returns one line
// for each signature it checked. dir holds the assets, SHA256SUMS, SHA256SUMS.asc and, once
// published, cosign's bundle; SHA256SUMS lists every file but those three. Every .rpm it lists must
// carry a header signature by the key and the payload its header's digest names, every Arch package
// a listed <file>.sig by the key, and mica.asc, which it lists, must be that key.
func Release(dir string, armoredKey []byte) ([]string, error) {
	key, fpr, err := readKey(armoredKey)
	if err != nil {
		return nil, err
	}
	sums, err := os.ReadFile(filepath.Join(dir, Sums))
	if err != nil {
		return nil, err
	}
	asc, err := os.ReadFile(filepath.Join(dir, SumsSignature))
	if err != nil {
		return nil, err
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(key, bytes.NewReader(sums), bytes.NewReader(asc), nil); err != nil {
		return nil, fmt.Errorf("%s is not a good signature of %s by %s: %w", SumsSignature, Sums, fpr, err)
	}
	list, err := CheckSums(dir, SumsSignature, SumsCosign)
	if err != nil {
		return nil, err
	}
	lines := []string{fmt.Sprintf("%s: a good signature by %s of %s, which lists %d file(s) with their SHA-256", SumsSignature, fpr, Sums, len(list))}
	listed := map[string]bool{}
	for _, s := range list {
		listed[s.Name] = true
	}
	var errs []error
	for _, s := range list {
		path := filepath.Join(dir, s.Name)
		switch {
		case strings.HasSuffix(s.Name, ".rpm"):
			if err := checkRPM(key, path); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", s.Name, err))
				continue
			}
			lines = append(lines, fmt.Sprintf("%s: a good header signature by %s, and the payload its header's SHA-256 names", s.Name, fpr))
		case strings.HasSuffix(s.Name, pkgfile.ArchExt):
			sig := s.Name + ArchSignatureExt
			if !listed[sig] {
				errs = append(errs, fmt.Errorf("%s: %s is not listed in %s", s.Name, sig, Sums))
				continue
			}
			if err := checkDetached(key, path, path+ArchSignatureExt); err != nil {
				errs = append(errs, fmt.Errorf("%s is not a good signature of %s by %s: %w", sig, s.Name, fpr, err))
				continue
			}
			lines = append(lines, fmt.Sprintf("%s: a good detached signature by %s in %s", s.Name, fpr, sig))
		case strings.HasSuffix(s.Name, ArchSignatureExt):
			if pkg := strings.TrimSuffix(s.Name, ArchSignatureExt); !strings.HasSuffix(pkg, pkgfile.ArchExt) || !listed[pkg] {
				errs = append(errs, fmt.Errorf("%s signs no Arch package %s lists", s.Name, Sums))
			}
		case s.Name == PublicKey:
			b, err := os.ReadFile(path)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if _, got, err := readKey(b); err != nil || got != fpr {
				errs = append(errs, fmt.Errorf("%s is not the key %s (%s, %v)", PublicKey, fpr, got, err))
			}
		}
	}
	if !listed[PublicKey] {
		errs = append(errs, fmt.Errorf("%s does not list %s", Sums, PublicKey))
	}
	return lines, errors.Join(errs...)
}

// readKey reads one armored OpenPGP public key and returns it with its primary key's fingerprint,
// in upper-case hex as gpg prints it.
func readKey(armored []byte) (openpgp.EntityList, string, error) {
	key, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(armored))
	if err != nil {
		return nil, "", fmt.Errorf("the public key: %w", err)
	}
	if len(key) != 1 {
		return nil, "", fmt.Errorf("the public key holds %d key(s), not one", len(key))
	}
	return key, strings.ToUpper(hex.EncodeToString(key[0].PrimaryKey.Fingerprint)), nil
}

// checkRPM checks that the rpm at path carries at least one header signature, that each is a good
// one by key, and that its payload is the one the signed header's digest names.
func checkRPM(key openpgp.EntityList, path string) error {
	s, err := pkgfile.ReadRPMSigned(path)
	if err != nil {
		return err
	}
	if len(s.Signatures) == 0 {
		return errors.New("no header signature")
	}
	for _, sig := range s.Signatures {
		if _, err := openpgp.CheckDetachedSignature(key, bytes.NewReader(s.Header), bytes.NewReader(sig), nil); err != nil {
			return fmt.Errorf("the header signature is not a good one by the key: %w", err)
		}
	}
	if d := sha256.Sum256(s.Payload); hex.EncodeToString(d[:]) != s.PayloadSHA256 {
		return fmt.Errorf("the payload's SHA-256 is %x, and the signed header names %s", d, s.PayloadSHA256)
	}
	return nil
}

// checkDetached checks the binary detached signature at sig of the file at path.
func checkDetached(key openpgp.EntityList, path, sig string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	s, err := os.Open(sig)
	if err != nil {
		return err
	}
	defer s.Close()
	_, err = openpgp.CheckDetachedSignature(key, f, s, nil)
	return err
}
