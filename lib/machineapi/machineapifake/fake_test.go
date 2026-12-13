package machineapifake_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/machineapi/machineapifake"
	"github.com/garamsh/mvmd/lib/machineapi/machineapitest"
)

const zone = "m.example.test"

func spec() machineapi.Spec {
	return machineapi.Spec{
		Image:         "registry.example.test/app@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		CPU:           1,
		MemoryBytes:   512 << 20,
		RootDiskBytes: 1 << 30,
		Volumes:       []machineapi.Volume{{Name: "data", SizeBytes: 1 << 30, MountPath: "/data"}},
		Services:      []machineapi.Service{{Name: "web", Port: 8080, Protocol: machineapi.ServiceHTTP}},
	}
}

// gatewayKeys returns n gateway keys of new X25519 key pairs, whose private keys are dropped:
// no scenario opens a value.
func gatewayKeys(t *testing.T, n int) []machineapi.GatewayKey {
	var keys []machineapi.GatewayKey
	for range n {
		k, err := ecdh.X25519().GenerateKey(rand.Reader)
		require.NoError(t, err)
		keys = append(keys, machineapi.NewGatewayKey(k.PublicKey().Bytes()))
	}
	return keys
}

func TestFake_PassesTheConformanceTest(t *testing.T) {
	s := machineapifake.Start(t, machineapifake.Options{
		GatewayKeys:  gatewayKeys(t, 2),
		Zone:         zone,
		AliasDomains: map[string][]string{"garam": {"workspaces.example.test", "shared.example.test"}, "functions": {"shared.example.test"}},
		Latency:      300 * time.Millisecond,
		Forbidden:    []netip.Prefix{netip.MustParsePrefix("192.168.0.0/24")},
	})
	caller, key, cert := s.ClientWithPair("garam", machineapifake.CallerRole)
	machineapitest.Run(t, machineapitest.Config{
		Forbidden:   netip.MustParsePrefix("192.168.0.0/24"),
		Caller:      caller,
		HTTP:        s.HTTPClient(key, cert),
		URL:         s.URL,
		CallerKey:   key,
		CallerCert:  cert,
		Anonymous:   s.AnonymousClient(),
		Token:       func(_ *testing.T, name string) string { return s.Token(name) },
		Other:       s.Client("functions"),
		OtherRole:   s.ClientOfRole("garam", "operator"),
		ExpireLog:   func(*testing.T) { s.ExpireLog("garam") },
		Zone:        zone,
		AliasDomain: "workspaces.example.test", SharedAliasDomain: "shared.example.test",
		Spec:    spec(),
		Timeout: 10 * time.Second,
		Symlink: func(t *testing.T, machine, path, target string) {
			require.NoError(t, s.Symlink("garam", machine, path, target))
		},
		Stall: func(output string) []string { return []string{"stall", output} },
		Echo:  []string{"cat"},
		ForgetOutput: func(t *testing.T, machine, id string) uint64 {
			return s.ForgetOutput("garam", machine, id)
		},
	})
}

func TestFake_AnswersAPathItDoesNotServeWithTheErrorBody(t *testing.T) {
	s := machineapifake.Start(t, machineapifake.Options{Zone: zone})
	_, err := s.Client("garam").Machine(t.Context(), "")
	var e *machineapi.Error
	require.True(t, errors.As(err, &e), "refused: %v", err)
	assert.Equal(t, http.StatusNotFound, e.Status)
	assert.Equal(t, machineapi.CodeNotFound, e.Code, "with a code")
}

func TestFake_RefusesABodyThatIsNotOneValueWithinTheLimit(t *testing.T) {
	s := machineapifake.Start(t, machineapifake.Options{Zone: zone})
	_, key, cert := s.ClientWithPair("garam", machineapifake.CallerRole)
	hc := s.HTTPClient(key, cert)
	for body, want := range map[string]int{
		"": http.StatusNotFound, "{}": http.StatusNotFound,
		"{} {}": http.StatusBadRequest, `{"graceSeconds":1}]`: http.StatusBadRequest,
		strings.Repeat(" ", 4<<20) + "{}": http.StatusRequestEntityTooLarge,
	} {
		// A stop of no Machine: 404 is a body the server took.
		resp, err := hc.Post(s.URL+machineapi.PathPrefix+"machines/none/stop", "application/json", strings.NewReader(body))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, want, resp.StatusCode, "a body of %d bytes beginning %.20q", len(body), body)
	}
}

func TestFake_RefusesACursorOlderThanTheLogKeeps(t *testing.T) {
	s := machineapifake.Start(t, machineapifake.Options{Zone: zone, LogSize: 2, Latency: time.Hour})
	c := s.Client("garam")
	start, err := c.Machines(t.Context())
	require.NoError(t, err)
	for i := range 3 {
		_, _, err := c.CreateMachine(t.Context(), "m"+strconv.Itoa(i), spec())
		require.NoError(t, err)
	}
	page, err := c.Events(t.Context(), "")
	require.NoError(t, err)
	require.Len(t, page.Events, 2, "the log keeps its newest 2")

	_, err = c.Events(t.Context(), start.Cursor)
	var e *machineapi.Error
	require.True(t, errors.As(err, &e), "refused: %v", err)
	assert.Equal(t, http.StatusGone, e.Status)
	assert.Equal(t, machineapi.CodeCursorExpired, e.Code)

	kept, err := c.Events(t.Context(), "1")
	require.NoError(t, err, "the cursor just before the oldest event kept misses nothing")
	assert.Len(t, kept.Events, 2)
}

func TestFake_SetGatewayKeysRotatesTheKeysItListsAndTakesASecretSealedTo(t *testing.T) {
	keys := gatewayKeys(t, 2)
	s := machineapifake.Start(t, machineapifake.Options{GatewayKeys: keys[:1]})
	c := s.Client("garam")
	put := func(k machineapi.GatewayKey) error {
		r, err := machineapi.SealSecret(k, "garam", "github", machineapi.SecretRequest{Hosts: []string{"api.github.com"}}, []byte("v"), nil)
		require.NoError(t, err)
		_, _, err = c.PutSecret(t.Context(), "github", r)
		return err
	}
	require.NoError(t, put(keys[0]))
	require.Error(t, put(keys[1]), "a key the fake does not list is refused")

	s.SetGatewayKeys(keys[1:])
	listed, err := c.GatewayKeys(t.Context())
	require.NoError(t, err)
	assert.Equal(t, keys[1:], listed)
	held, err := c.Secret(t.Context(), "github")
	require.NoError(t, err)
	assert.Equal(t, keys[0].ID, held.KeyID, "a secret sealed to the key rotated out is kept")
	require.Error(t, put(keys[0]), "the key rotated out is refused")
	require.NoError(t, put(keys[1]), "control: the key rotated in is taken")
}
