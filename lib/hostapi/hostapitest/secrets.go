package hostapitest

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/hostapi"
)

// GatewaySecrets checks that the implementation c calls takes a set of secrets for its egress
// gateway at a revision and again at the same one, refuses one of a lower revision with 409
// CodeStaleSecrets and one whose secret it would not put in with 422, and that no refusal holds a
// sealed value or a sealed client secret it was sent. set is a set the implementation takes, whose
// secrets hold sealed values; the check sends it at revisions from base on.
func GatewaySecrets(t *testing.T, c *hostapi.Client, set hostapi.GatewaySecrets, base int64) {
	t.Helper()
	require.NotEmpty(t, set.Secrets, "the set holds a secret")
	at := func(rev int64) hostapi.GatewaySecrets {
		s := set
		s.Revision = rev
		return s
	}
	refused := func(t *testing.T, err error, status int) *hostapi.Error {
		t.Helper()
		var e *hostapi.Error
		require.True(t, errors.As(err, &e), "refused with a host API error: %v", err)
		assert.Equal(t, status, e.Status)
		for _, sc := range set.Secrets {
			for _, v := range []hostapi.SecretValue{sc.Sealed, oauthSecret(sc)} {
				if v != "" {
					assert.NotContains(t, e.Message+strings.Join(e.Fields, " "), string(v), "the refusal holds no sealed value")
				}
			}
		}
		return e
	}
	t.Run("takes a set and the same revision again", func(t *testing.T) {
		require.NoError(t, c.PutGatewaySecrets(t.Context(), at(base+1)))
		require.NoError(t, c.PutGatewaySecrets(t.Context(), at(base+1)))
	})
	t.Run("refuses a lower revision", func(t *testing.T) {
		e := refused(t, c.PutGatewaySecrets(t.Context(), at(base)), http.StatusConflict)
		assert.Equal(t, hostapi.CodeStaleSecrets, e.Code)
	})
	t.Run("refuses a secret it would not put in", func(t *testing.T) {
		bad := at(base + 2)
		bad.Secrets = append([]hostapi.GatewaySecret(nil), set.Secrets...)
		bad.Secrets[0].Provider = "unknown"
		refused(t, c.PutGatewaySecrets(t.Context(), bad), http.StatusUnprocessableEntity)
	})
	t.Run("refuses a secret whose sealed value or key ID is not of their form", func(t *testing.T) {
		for name, change := range map[string]func(*hostapi.GatewaySecret){
			"no sealed value":           func(s *hostapi.GatewaySecret) { s.Sealed = "" },
			"a sealed value not base64": func(s *hostapi.GatewaySecret) { s.Sealed = "not base64!" },
			"a key ID not hex":          func(s *hostapi.GatewaySecret) { s.KeyID = strings.Repeat("Z", 64) },
		} {
			bad := at(base + 2)
			bad.Secrets = append([]hostapi.GatewaySecret(nil), set.Secrets...)
			change(&bad.Secrets[0])
			e := refused(t, c.PutGatewaySecrets(t.Context(), bad), http.StatusUnprocessableEntity)
			assert.NotEmpty(t, e.Message, name)
		}
	})
}

func oauthSecret(sc hostapi.GatewaySecret) hostapi.SecretValue {
	if sc.OAuthRefresh == nil {
		return ""
	}
	return sc.OAuthRefresh.SealedClientSecret
}
