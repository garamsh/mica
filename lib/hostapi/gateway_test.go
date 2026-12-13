package hostapi_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/hostapi"
)

func TestGatewaySecrets_PrintNoValueAndSendEvery(t *testing.T) {
	set := hostapi.GatewaySecrets{Revision: 3, Secrets: []hostapi.GatewaySecret{{
		Caller: "garam", Name: "oauth", Hosts: []string{"example.com"}, Sealed: "rt_PRINTED", KeyID: "k",
		OAuthRefresh: &hostapi.GatewayOAuthRefresh{TokenURL: "https://auth.example/token", ClientID: "cid", SealedClientSecret: "cs_PRINTED"},
	}}}
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		out := fmt.Sprintf(format, set) + fmt.Sprintf(format, *set.Secrets[0].OAuthRefresh)
		assert.NotContains(t, out, "PRINTED", "%s prints a value", format)
		assert.Contains(t, out, "<set>", "control: %s shows that one is there", format)
	}
	assert.Empty(t, fmt.Sprint(hostapi.SecretValue("")), "an empty value prints empty")

	b, err := json.Marshal(set)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"rt_PRINTED"`, "the wire carries the sealed value to the host")
	assert.Contains(t, string(b), `"cs_PRINTED"`, "and the sealed client secret")
}
