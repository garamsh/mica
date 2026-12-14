package egressapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
)

// maxAnswer bounds an answer the client reads: a Health, an Authority, whose certificate names up
// to MaxHosts names of 253 characters, or an ErrorAnswer.
const maxAnswer = 1 << 20

// Error is a refusal or failure the control API answered: its status and message. Read it with
// errors.As.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("egress control API %d: %s", e.Status, e.Message) }

// Client calls the control API of the gateway on one host, over its unix socket.
type Client struct {
	http *http.Client
}

// NewClient returns a Client for the control API served on the unix socket at socket, such as
// wire.EgressControlSocket.
func NewClient(socket string) *Client {
	var d net.Dialer
	return &Client{http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return d.DialContext(ctx, "unix", socket) },
	}}}
}

// SetTable sets the gateway's whole table. A table the gateway refuses is an *Error, and the
// gateway keeps the table it had.
func (c *Client) SetTable(ctx context.Context, t Table) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPut, TablePath, bytes.NewReader(b))
	return err
}

// Health returns the gateway's health.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var h Health
	data, err := c.do(ctx, http.MethodGet, HealthPath, nil)
	if err != nil {
		return Health{}, err
	}
	return h, json.Unmarshal(data, &h)
}

// Authority returns the certificate of the workspace id's CA, in PEM. A workspace the gateway
// holds no CA for is an *Error of status 404.
func (c *Client) Authority(ctx context.Context, id string) (string, error) {
	var a Authority
	data, err := c.do(ctx, http.MethodGet, AuthorityPath(id), nil)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(data, &a); err != nil {
		return "", err
	}
	return a.Certificate, nil
}

// Keys returns the public keys of the private keys the gateway holds, ordered by ID.
func (c *Client) Keys(ctx context.Context) ([]Key, error) {
	var k Keys
	data, err := c.do(ctx, http.MethodGet, KeysPath, nil)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &k); err != nil {
		return nil, err
	}
	return k.Keys, nil
}

// Records returns the gateway's records after the sequence after of the epoch given; an epoch
// the gateway does not have, such as "", is answered every record it holds.
func (c *Client) Records(ctx context.Context, epoch string, after int64) (Records, error) {
	var r Records
	data, err := c.do(ctx, http.MethodGet, recordsQuery(epoch, after, "after"), nil)
	if err != nil {
		return Records{}, err
	}
	return r, json.Unmarshal(data, &r)
}

// Forget has the gateway forget its records of the epoch up to and including through, which the
// caller keeps. A gateway of another epoch forgets none.
func (c *Client) Forget(ctx context.Context, epoch string, through int64) error {
	_, err := c.do(ctx, http.MethodDelete, recordsQuery(epoch, through, "through"), nil)
	return err
}

func recordsQuery(epoch string, seq int64, name string) string {
	return RecordsPath + "?" + url.Values{"epoch": {epoch}, name: {strconv.FormatInt(seq, 10)}}.Encode()
}

// do sends body and returns the answer's body. An answer of 400 or above is an *Error.
func (c *Client) do(ctx context.Context, method, path string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://egress"+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		var a ErrorAnswer
		if json.Unmarshal(data, &a) != nil || a.Message == "" {
			a.Message = http.StatusText(resp.StatusCode)
		}
		return nil, &Error{Status: resp.StatusCode, Message: a.Message}
	}
	return data, nil
}
