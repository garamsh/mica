package singlehost

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path"
	"slices"
	"time"

	"github.com/garamsh/mvmd/lib/atomicfile"
	"github.com/garamsh/mvmd/lib/wire"
)

// zoneIsSetups refuses a zone certificate setup did not write, one its zone authority did not sign,
// and a zone key without a certificate beside it, before setup makes anything.
func (h Host) zoneIsSetups() error {
	ca, _ := h.readZoneAuthority()
	b, err := os.ReadFile(h.path(ZoneCert))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if _, err := os.Lstat(h.path(ZoneKey)); err == nil {
			return fmt.Errorf("%s is there without %s, so it was not written by setup single-host: move it away and run this again to have both written", ZoneKey, ZoneCert)
		}
		return nil
	case err != nil:
		return err
	}
	cert, err := parseCertPEM(b)
	if err != nil || ca == nil || cert.CheckSignatureFrom(ca) != nil {
		return fmt.Errorf("%s was not written by setup single-host, whose zone authority %s did not sign it: move it and %s away and run this again to have them written", ZoneCert, ZoneAuthority, ZoneKey)
	}
	return nil
}

// zone keeps the zone's certificate and key mvm-proxy serves, issued from setup's zone authority,
// and returns that authority. It makes the authority where there is none valid beyond renewWithin,
// issues the zone's certificate again where it is not the authority's for *.garam.run and its key,
// or ends within renewWithin, and marks mvm-proxy changed when it does. It makes the directories
// mvm-proxy reads the pair and hostd's routes from, in mvm-proxy's group.
func (h Host) zone(ctx context.Context, changed map[string]bool) (*x509.Certificate, error) {
	for _, d := range []string{path.Dir(ZoneCert), wire.ProxyRoutesDir} {
		if _, err := h.Commands.Run(ctx, "install", "-d", "-o", "root", "-g", proxyUser, "-m", "0750", h.path(d)); err != nil {
			return nil, err
		}
	}
	now := h.Now()
	ca, caKey := h.readZoneAuthority()
	if ca == nil || ca.NotAfter.Sub(now) <= renewWithin {
		var err error
		if ca, caKey, err = h.makeZoneAuthority(now); err != nil {
			return nil, err
		}
	}
	if h.validZone(ca, now) {
		h.logf("kept the zone's certificate %s, valid until %s", ZoneCert, ca.NotAfter.Format(time.RFC3339))
		return ca, nil
	}
	if err := h.issueZone(ctx, ca, caKey, now); err != nil {
		return nil, err
	}
	changed["mvm-proxy.service"] = true
	return ca, nil
}

// readZoneAuthority returns the zone authority and its key, nil where either is missing, does
// not parse or does not match the other.
func (h Host) readZoneAuthority() (*x509.Certificate, *ecdsa.PrivateKey) {
	b, err := os.ReadFile(h.path(ZoneAuthority))
	if err != nil {
		return nil, nil
	}
	ca, err := parseCertPEM(b)
	if err != nil {
		return nil, nil
	}
	key, err := readKeyPEM(h.path(zoneAuthorityKey))
	if err != nil || !key.PublicKey.Equal(ca.PublicKey) {
		return nil, nil
	}
	return ca, key
}

// makeZoneAuthority makes the zone authority: a key of its own, valid zoneLife, that names only
// garam.run and the names under it, so that it vouches for no other name a caller dials.
func (h Host) makeZoneAuthority(now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := newSerial()
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "mvmctl setup single-host zone authority for " + Zone},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(zoneLife),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
		PermittedDNSDomainsCritical: true, PermittedDNSDomains: []string{Zone},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(h.path(Dir), 0o700); err != nil {
		return nil, nil, err
	}
	if err := atomicfile.Write(h.path(zoneAuthorityKey), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return nil, nil, err
	}
	if err := atomicfile.Write(h.path(ZoneAuthority), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return nil, nil, err
	}
	h.logf("made the zone authority %s, valid until %s", ZoneAuthority, ca.NotAfter.Format(time.RFC3339))
	return ca, key, nil
}

// validZone reports whether the zone's certificate and key are there, match, name *.garam.run
// alone, chain to ca and stay valid beyond renewWithin.
func (h Host) validZone(ca *x509.Certificate, now time.Time) bool {
	b, err := os.ReadFile(h.path(ZoneCert))
	if err != nil {
		return false
	}
	cert, err := parseCertPEM(b)
	if err != nil {
		return false
	}
	key, err := readKeyPEM(h.path(ZoneKey))
	if err != nil || !key.PublicKey.Equal(cert.PublicKey) || !slices.Equal(cert.DNSNames, []string{"*." + Zone}) {
		return false
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return false
	}
	return cert.NotAfter.Sub(now) > renewWithin
}

// issueZone issues the zone's certificate for a new key, valid as long as ca, and writes the
// certificate, then the key, which mvm-proxy's group reads: a run stopped between the two leaves a
// certificate of setup's that does not match its key, which the next run issues again.
func (h Host) issueZone(ctx context.Context, ca *x509.Certificate, caKey *ecdsa.PrivateKey, now time.Time) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := newSerial()
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "*." + Zone}, DNSNames: []string{"*." + Zone},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := atomicfile.Write(h.path(ZoneCert), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return err
	}
	if err := atomicfile.Write(h.path(ZoneKey), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o640); err != nil {
		return err
	}
	if _, err := h.Commands.Run(ctx, "chown", "root:"+proxyUser, h.path(ZoneKey)); err != nil {
		return err
	}
	h.logf("issued the zone's certificate %s for *.%s, valid until %s", ZoneCert, Zone, ca.NotAfter.Format(time.RFC3339))
	return nil
}

func parseCertPEM(b []byte) (*x509.Certificate, error) {
	block := firstBlock(b)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("holds no PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

func readKeyPEM(file string) (*ecdsa.PrivateKey, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	block := firstBlock(b)
	if block == nil {
		return nil, fmt.Errorf("%s holds no PEM key", file)
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s holds no ECDSA key", file)
	}
	return key, nil
}

func newSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
}
