// Package identity holds what naru's authorities and their callers agree on:
// the roles a certificate carries, the revocation list, the pairing code, the
// admission statement, the passphrase-encrypted person and recovery files and
// the sealed box.
package identity

import (
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"regexp"
	"time"
)

// Role is what a certificate lets its holder do. It is carried in the
// certificate's Subject OrganizationalUnit, exactly one.
type Role string

// The roles. Root, Operator, Reader and Automation are held by people and
// their tools; Host and Orch by the services; Caller by a use of the Machine API.
const (
	RoleRoot       Role = "root"
	RoleOperator   Role = "operator"
	RoleReader     Role = "reader"
	RoleAutomation Role = "automation"
	RoleHost       Role = "host"
	RoleOrch       Role = "orch"
	// RoleCaller is a use of the Machine API, such as garam; its Subject is the caller's name, a DNS
	// label (naru ADR 0108 item 4).
	RoleCaller Role = "caller"
)

var (
	// ErrRole is returned when a certificate does not carry exactly one known role.
	ErrRole = errors.New("certificate does not carry exactly one known role")
	// ErrRevoked is returned when a serial is on the revocation list.
	ErrRevoked = errors.New("certificate is revoked")
	// ErrNoChain is returned when there is no verified chain to read.
	ErrNoChain = errors.New("no verified certificate chain")
)

// Identity is who a caller is. Authorisation code reads only this.
type Identity struct {
	Subject string
	Role    Role
	// Serial is the certificate's serial number in lowercase hexadecimal.
	Serial string
	// NotAfter is when the certificate expires.
	NotAfter time.Time
	// PublicKey is the certificate's key, which a caller's renewal must not ask for again.
	PublicKey crypto.PublicKey
	// IPAddresses are the certificate's IP addresses, which a host's renewal keeps, and DNSNames
	// its DNS names, which an orch member's renewal keeps with them.
	IPAddresses []net.IP
	DNSNames    []string
}

// Valid reports whether r is one of the roles.
func (r Role) Valid() bool {
	switch r {
	case RoleRoot, RoleOperator, RoleReader, RoleAutomation, RoleHost, RoleOrch, RoleCaller:
		return true
	}
	return false
}

// RoleOf returns the role in the certificate's OrganizationalUnit.
func RoleOf(cert *x509.Certificate) (Role, error) {
	ou := cert.Subject.OrganizationalUnit
	if len(ou) != 1 {
		return "", fmt.Errorf("%w: %d organizational units", ErrRole, len(ou))
	}
	r := Role(ou[0])
	if !r.Valid() {
		return "", fmt.Errorf("%w: %q", ErrRole, ou[0])
	}
	return r, nil
}

// SerialOf returns the certificate's serial number in lowercase hexadecimal.
func SerialOf(cert *x509.Certificate) string {
	return cert.SerialNumber.Text(16)
}

// Authenticate turns the verified chains of a TLS connection into an Identity.
// The leaf of the first chain names the caller; the call is refused when any
// certificate of that chain is on crl. A nil crl revokes nothing.
func Authenticate(chains [][]*x509.Certificate, crl *CRL) (Identity, error) {
	if len(chains) == 0 || len(chains[0]) == 0 {
		return Identity{}, ErrNoChain
	}
	chain := chains[0]
	if err := crl.CheckChain(chain); err != nil {
		return Identity{}, err
	}
	leaf := chain[0]
	role, err := RoleOf(leaf)
	if err != nil {
		return Identity{}, err
	}
	if role == RoleCaller {
		if err := crl.CheckCaller(leaf); err != nil {
			return Identity{}, err
		}
	}
	if IsPersonRole(role) {
		if err := crl.CheckPerson(leaf); err != nil {
			return Identity{}, err
		}
	}
	return Identity{Subject: leaf.Subject.CommonName, Role: role, Serial: SerialOf(leaf), NotAfter: leaf.NotAfter, PublicKey: leaf.PublicKey, IPAddresses: leaf.IPAddresses, DNSNames: leaf.DNSNames}, nil
}

// callerName is what a caller is called: a DNS label.
var callerName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// IsPersonRole reports whether role is a person's, which the person renews from its own device and
// root or an operator revokes by name (naru ADR 0124): root, operator, reader and automation.
func IsPersonRole(role Role) bool {
	switch role {
	case RoleRoot, RoleOperator, RoleReader, RoleAutomation:
		return true
	}
	return false
}
