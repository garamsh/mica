package machineapi

import (
	"context"
	"net/http"

	"github.com/garamsh/mvmd/lib/sealed"
)

// GatewayKey is a public key of the server's egress gateways that a secret's value is sealed to
// (ADR 0104 items 1 and 2): its ID, the SHA-256 of PublicKey in lowercase hexadecimal; PublicKey,
// the key's 32 bytes, base64 in JSON; and the Algorithm a value is sealed with,
// sealed.Algorithm.
type GatewayKey struct {
	ID        string `json:"id"`
	PublicKey []byte `json:"publicKey"`
	Algorithm string `json:"algorithm"`
}

// GatewayKeyList is the body of GET .../gateway-keys: the server's gateway keys, ordered by ID.
type GatewayKeyList struct {
	Keys []GatewayKey `json:"keys"`
}

// NewGatewayKey returns the GatewayKey of the 32-byte X25519 public key pub.
func NewGatewayKey(pub []byte) GatewayKey {
	return GatewayKey{ID: sealed.KeyID(pub), PublicKey: pub, Algorithm: sealed.Algorithm}
}

// GatewayKeys returns the server's gateway keys, ordered by ID. A caller seals to the key whose
// ID it was configured with, and an answer that lacks it is a rotation the caller was not told of.
func (c *Client) GatewayKeys(ctx context.Context) ([]GatewayKey, error) {
	var l GatewayKeyList
	_, err := c.call(ctx, http.MethodGet, "gateway-keys", nil, nil, &l)
	return l.Keys, err
}
