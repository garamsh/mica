package machineapi

import (
	"context"
	"net/http"
)

// SpecRelease is the release of the specification of Version these types hold. It rises by one when
// the specification adds something within the version.
const SpecRelease uint32 = 13

// Info is the body of GET .../info: what the server speaks and offers.
type Info struct {
	Version     string `json:"version"`
	SpecRelease uint32 `json:"specRelease"`
	// Capabilities are every value a Machine of this server can report. GPU, which is a Machine's
	// own, is absent.
	Capabilities Capabilities `json:"capabilities"`
}

// Info returns the server's spec release and capabilities. A server of a release before the call
// answers it with a 404 *Error of CodeNotFound. A caller asks before it sends a field a later
// release added, since a server refuses a field it does not know.
func (c *Client) Info(ctx context.Context) (Info, error) {
	var i Info
	_, err := c.call(ctx, http.MethodGet, "info", nil, nil, &i)
	return i, err
}
