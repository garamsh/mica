package nodeauth

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const minimalConfig = `
nodeAPI:
  tls: {certFile: /etc/mica-node/tls.crt, keyFile: /etc/mica-node/tls.key}
`

func TestParse_AppliesTheDefaults(t *testing.T) {
	c, err := Parse([]byte(minimalConfig))
	require.NoError(t, err)
	assert.True(t, c.Authentication.ServiceAccount.On())
	assert.Equal(t, []string{"sandbox-node-api"}, c.Authentication.ServiceAccount.Audiences)
	assert.Equal(t, time.Hour, c.Authentication.ServiceAccount.MaxTokenLifetime)
	assert.Equal(t, 5*time.Second, *c.Authorization.Cache.AllowTTL)
	assert.Equal(t, 5*time.Second, *c.Authorization.Cache.DenyTTL)
	assert.Equal(t, defaultCacheSize, c.Authorization.Cache.Size)
	assert.False(t, c.Sessions.Enabled)
	assert.Empty(t, c.Authorization.AuthZEN.URL, "no decision server leaves the built-in rule")
}

func TestParse_ReadsEveryKey(t *testing.T) {
	c, err := Parse([]byte(`
nodeAPI:
  tls: {certFile: /c, keyFile: /k}
  authentication:
    serviceAccount: {enabled: false}
    jwt:
      - issuer: {url: "https://idp.example.com", audiences: [node], certificateAuthority: /ca}
        claimMappings:
          username: {claim: email, prefix: "idp:"}
          groups: {claim: roles, prefix: "idp:"}
          extra: [{key: example.com/team, claim: team}]
        maxTokenLifetime: 15m
    x509:
      - {name: corp, certificateAuthority: /corp.pem, username: {from: commonName, prefix: "corp:"}}
    spiffe:
      - {trustDomain: example.org, workloadAPISocket: /run/spire/agent.sock}
  authorization:
    authzen:
      url: https://pdp.example.com
      timeout: 100ms
      client: {oauth2: {tokenURL: "https://idp.example.com/token", clientID: mica-node, clientSecretFile: /s, scopes: [authzen]}}
    cache: {allowTTL: 0s, denyTTL: 30s, size: 10}
  sessions: {enabled: true, origins: ["https://screen.example.com", "http://localhost:8080", "https://xn--bcher-kva.example", "http://localhost:443"]}
`))
	require.NoError(t, err)
	assert.False(t, c.Authentication.ServiceAccount.On())
	assert.Equal(t, 15*time.Minute, c.Authentication.JWT[0].MaxTokenLifetime)
	assert.Equal(t, "idp:", *c.Authentication.JWT[0].ClaimMappings.Groups.Prefix)
	assert.Equal(t, Sessions{Enabled: true, Origins: []string{"https://screen.example.com", "http://localhost:8080", "https://xn--bcher-kva.example", "http://localhost:443"}}, c.Sessions)
	assert.Equal(t, FromCommonName, c.Authentication.X509[0].Username.From)
	assert.Equal(t, 100*time.Millisecond, c.Authorization.AuthZEN.Timeout)
	assert.Equal(t, time.Duration(0), *c.Authorization.Cache.AllowTTL, "an explicit 0 is no caching")
	assert.Equal(t, 30*time.Second, *c.Authorization.Cache.DenyTTL)
}

func TestParse_Refusals(t *testing.T) {
	for _, tc := range []struct{ name, yaml string }{
		{"no serving pair", "nodeAPI: {}"},
		{"unknown key", minimalConfig + "  surprise: 1\n"},
		{"username prefix not set", minimalConfig + `  authentication:
    jwt: [{issuer: {url: "https://idp.example.com", audiences: [a]}, claimMappings: {username: {claim: sub}}}]
`},
		{"issuer not https", minimalConfig + `  authentication:
    jwt: [{issuer: {url: "http://idp.example.com", audiences: [a]}, claimMappings: {username: {prefix: ""}}}]
`},
		{"no audience", minimalConfig + `  authentication:
    jwt: [{issuer: {url: "https://idp.example.com"}, claimMappings: {username: {prefix: ""}}}]
`},
		{"x509 prefix not set", minimalConfig + `  authentication:
    x509: [{name: corp, certificateAuthority: /c, username: {from: commonName}}]
`},
		{"spiffe with two bundle sources", minimalConfig + `  authentication:
    spiffe: [{trustDomain: example.org, bundleFile: /b, workloadAPISocket: /s}]
`},
		{"nothing accepted", minimalConfig + `  authentication:
    serviceAccount: {enabled: false}
`},
		{"two decision server clients", minimalConfig + `  authorization:
    authzen: {url: "https://pdp", client: {tls: {certFile: /c, keyFile: /k}, serviceAccountToken: {audience: pdp}}}
`},
		{"no decision server client", minimalConfig + `  authorization:
    authzen: {url: "https://pdp"}
`},
		{"TTL above 60s", minimalConfig + `  authorization:
    cache: {allowTTL: 61s}
`},
		{"unknown key of sessions", minimalConfig + "  sessions: {enable: true}\n"},
		{"origin with a path", minimalConfig + "  sessions: {origins: [\"https://screen.example.com/\"]}\n"},
		{"origin of any site", minimalConfig + "  sessions: {origins: [\"*\"]}\n"},
		{"origin of a page with none", minimalConfig + "  sessions: {origins: [\"null\"]}\n"},
		{"origin with no scheme", minimalConfig + "  sessions: {origins: [screen.example.com]}\n"},
		{"origin with its scheme's port", minimalConfig + "  sessions: {origins: [\"https://screen.example.com:443\"]}\n"},
		{"origin with http's port", minimalConfig + "  sessions: {origins: [\"http://localhost:80\"]}\n"},
		{"origin with an empty port", minimalConfig + "  sessions: {origins: [\"https://screen.example.com:\"]}\n"},
		{"origin with letters beyond ASCII", minimalConfig + "  sessions: {origins: [\"https://bücher.example\"]}\n"},
		{"origin in capitals", minimalConfig + "  sessions: {origins: [\"https://Screen.example.com\"]}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			assert.Error(t, err)
		})
	}
}

func TestParse_PreviewURLTemplate(t *testing.T) {
	c, err := Parse([]byte(minimalConfig))
	require.NoError(t, err)
	assert.True(t, c.Preview.URLs.IsZero(), "no template answers ports without a URL")

	c, err = Parse([]byte(minimalConfig + "  preview: {urlTemplate: \"https://{port}-{sandbox}.preview.example.com/\"}\n"))
	require.NoError(t, err)
	assert.Equal(t, "https://8080-0123456789abcdef0123456789abcdef.preview.example.com/", c.Preview.URLs.URL(8080, "01234567-89ab-cdef-0123-456789abcdef"))

	_, err = Parse([]byte(minimalConfig + "  preview: {urlTemplate: \"https://{port}-{name}.preview.example.com/\"}\n"))
	assert.ErrorContains(t, err, "preview.urlTemplate")
}

func TestLoadMetricsAddress(t *testing.T) {
	write := func(t *testing.T, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "node.yaml")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}
	addr, err := LoadMetricsAddress(write(t, "metricsAddress: 127.0.0.1:9465\n"+minimalConfig))
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:9465", addr)

	addr, err = LoadMetricsAddress(write(t, minimalConfig))
	require.NoError(t, err)
	assert.Empty(t, addr, "no metricsAddress serves no metrics")

	_, err = LoadMetricsAddress(write(t, "metricsAddress: \"9465\"\n"+minimalConfig))
	require.ErrorContains(t, err, "metricsAddress")

	c, err := Parse([]byte("metricsAddress: 127.0.0.1:9465\n" + minimalConfig))
	require.NoError(t, err, "the nodeAPI section reads beside metricsAddress")
	assert.Equal(t, "/etc/mica-node/tls.crt", c.TLS.CertFile)
}
