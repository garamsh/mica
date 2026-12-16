// Package keys reads the egress gateway's private keys from its key directory (ADR 0104 item 3):
// one PKCS#8 PEM file of an X25519 key each, which only the gateway's user may read.
package keys

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/garamsh/mvmd/lib/atomicfile"
	"github.com/garamsh/mvmd/lib/sealed"
)

// maxFile bounds a key file read: a PEM X25519 key is about 120 bytes.
const maxFile = 64 << 10

// euid is the gateway's user, who must own each key file: the process's effective user.
var euid = os.Geteuid

// Load returns the keys of the files of dir, by ID, and an error for each file it refused: one that
// is not a regular file (a link is refused, not followed), one another user than the gateway's
// owns or that a group or other may read or write, and one that is not an X25519 private key in
// PKCS#8 PEM. An entry whose name begins with a dot is skipped. A dir of "" holds no key. An error
// names the file and never quotes its content.
func Load(dir string) (map[string]*ecdh.PrivateKey, []error) {
	keys := map[string]*ecdh.PrivateKey{}
	if dir == "" {
		return keys, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return keys, []error{fmt.Errorf("read the key directory: %w", err)}
	}
	var errs []error
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		k, err := load(path)
		if err != nil {
			errs = append(errs, fmt.Errorf("the key file %s: %w", path, err))
			continue
		}
		keys[sealed.KeyID(k.PublicKey().Bytes())] = k
	}
	return keys, errs
}

// load reads the key at path, opened without following a link, and checks the file it opened.
func load(path string) (*ecdh.PrivateKey, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, errors.New("is a link, which the gateway does not follow")
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.Mode().IsRegular():
		return nil, errors.New("is not a regular file")
	case !ok || int(st.Uid) != euid():
		return nil, fmt.Errorf("is not owned by the gateway's user, uid %d", euid())
	case fi.Mode().Perm()&0o077 != 0:
		return nil, fmt.Errorf("has the mode %v: another user may read or write it, so it is refused until it is 0600", fi.Mode().Perm())
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, err
	}
	defer clear(b)
	if len(b) > maxFile {
		return nil, fmt.Errorf("is above %d bytes", maxFile)
	}
	return sealed.ParsePrivateKey(b)
}

// CreatedKey is the name of the key file Create makes.
const CreatedKey = "gateway.pem"

// Create makes an X25519 private key in dir, as the file CreatedKey in PKCS#8 PEM, mode 0600, the
// form Load takes and mvmctl's setup single-host writes, when Load finds no key in dir, so that a
// gateway run on its own on a PC has a key to seal secrets to (ADR 0124 item 6). It returns the ID
// of the key it made, or "" when dir holds a key already. It makes no directory, since dir is its
// caller's, mode 0700, and refuses to replace a file at CreatedKey that Load refused.
func Create(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("no key directory to make a key in")
	}
	if held, _ := Load(dir); len(held) > 0 {
		return "", nil
	}
	path := filepath.Join(dir, CreatedKey)
	switch _, err := os.Lstat(path); {
	case err == nil:
		return "", fmt.Errorf("the key file %s exists and is not a key the gateway takes, so no key is made over it", path)
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return "", err
	}
	defer clear(der)
	b := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	defer clear(b)
	if err := atomicfile.Write(path, b, 0o600); err != nil {
		return "", err
	}
	return sealed.KeyID(k.PublicKey().Bytes()), nil
}

// IDs returns the IDs of keys, sorted.
func IDs(keys map[string]*ecdh.PrivateKey) []string {
	ids := make([]string, 0, len(keys))
	for id := range keys {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
