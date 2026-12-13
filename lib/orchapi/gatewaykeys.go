package orchapi

import (
	"context"
	"net/http"
	"net/url"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// GatewayKeySpec is a gateway key as the operator adds it: PEM, the PUBLIC KEY block openssl pkey
// -pubout writes of an X25519 key whose private half the egress gateways hold (ADR 0104 item 2).
type GatewayKeySpec struct {
	PEM string `json:"pem"`
}

// CodeGatewayKeyInUse is the Code of the 409 to a gateway key's delete while a secret is sealed to
// it: the secret is sealed again to another key, or deleted, first.
const CodeGatewayKeyInUse = "gateway-key-in-use"

// AddGatewayKey adds the key, which a secret's value may then be sealed to. Adding a key orch
// holds answers it again.
func (c *Client) AddGatewayKey(ctx context.Context, spec GatewayKeySpec) (machineapi.GatewayKey, error) {
	var out machineapi.GatewayKey
	return out, c.do(ctx, http.MethodPost, "/v1/gateway-keys", nil, spec, &out)
}

// GatewayKeys lists the gateway keys, ordered by ID.
func (c *Client) GatewayKeys(ctx context.Context) ([]machineapi.GatewayKey, error) {
	var out []machineapi.GatewayKey
	return out, c.do(ctx, http.MethodGet, "/v1/gateway-keys", nil, nil, &out)
}

// DeleteGatewayKey removes the key id. It is refused, with CodeGatewayKeyInUse, while a secret is
// sealed to it.
func (c *Client) DeleteGatewayKey(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/v1/gateway-keys/"+url.PathEscape(id), nil, nil, nil)
}
