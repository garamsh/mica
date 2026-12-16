package singlehost

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/garamsh/mvmd/lib/atomicfile"
	"github.com/garamsh/mvmd/lib/wire"
	"github.com/garamsh/sluice/sealed"
)

// egressUser is the egress gateway's user and group, which owns the gateway key and reads its
// directory.
const egressUser = wire.EgressUser

// readGatewayKey reads setup's gateway key, GatewayKey: nil where there is none, and an error
// naming the file where it is not a regular file holding an X25519 private key in PKCS #8 PEM,
// which setup did not write.
func (h Host) readGatewayKey() (*ecdh.PrivateKey, error) {
	p := h.path(GatewayKey)
	info, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case !info.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file, so it was not written by setup single-host: move it away and run this again to have a key made", GatewayKey)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	key, err := sealed.ParsePrivateKey(b)
	if err != nil {
		return nil, fmt.Errorf("%s %w, so it was not written by setup single-host: move it away and run this again to have a key made", GatewayKey, err)
	}
	return key, nil
}

// gatewayKey keeps setup's gateway key, GatewayKey, and returns its public half's 32 bytes. It
// makes GatewayKeysDir, root's in sluice's group, mode 0750, so sluice reads it and cannot
// swap the entries setup reads and gives it; makes the key where there is none; and keeps one that
// readGatewayKey reads, which Setup has checked before it made anything. The key is sluice's,
// mode 0600, as sluice takes a key file (ADR 0104 item 3). It marks sluice changed when it
// makes the key, so the gateway's restart lists it at once.
func (h Host) gatewayKey(ctx context.Context, changed map[string]bool) ([]byte, error) {
	if _, err := h.Commands.Run(ctx, "install", "-d", "-o", "root", "-g", egressUser, "-m", "0750", h.path(GatewayKeysDir)); err != nil {
		return nil, err
	}
	key, err := h.readGatewayKey()
	switch {
	case err != nil:
		return nil, err
	case key == nil:
		if key, err = h.makeGatewayKey(); err != nil {
			return nil, err
		}
		changed["sluice.service"] = true
	default:
		h.logf("kept the gateway key %s, ID %s", GatewayKey, sealed.KeyID(key.PublicKey().Bytes()))
	}
	p := h.path(GatewayKey)
	if err := os.Chmod(p, 0o600); err != nil {
		return nil, err
	}
	if _, err := h.Commands.Run(ctx, "chown", egressUser+":"+egressUser, p); err != nil {
		return nil, err
	}
	return key.PublicKey().Bytes(), nil
}

// makeGatewayKey makes an X25519 key and writes it to GatewayKey, mode 0600.
func (h Host) makeGatewayKey() (*ecdh.PrivateKey, error) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := atomicfile.Write(h.path(GatewayKey), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return nil, err
	}
	h.logf("made the gateway key %s, ID %s", GatewayKey, sealed.KeyID(key.PublicKey().Bytes()))
	return key, nil
}

// gatewayKeyPEM is the public half pub of the gateway key in PEM as openssl pkey -pubout writes
// it, which sealed.ParsePublicKey reads.
func gatewayKeyPEM(pub []byte) ([]byte, error) {
	k, err := ecdh.X25519().NewPublicKey(pub)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}
