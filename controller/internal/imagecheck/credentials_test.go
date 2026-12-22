package imagecheck_test

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/controller/internal/imagecheck"
)

func dockerConfigSecret(name, config string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(config)},
	}
}

func TestCredentials_ReadTheTwoPullSecretTypes(t *testing.T) {
	auth := base64.StdEncoding.EncodeToString([]byte("robot:s3cret"))
	var creds imagecheck.Credentials
	require.NoError(t, creds.Add(dockerConfigSecret("json", `{"auths":{"https://registry.example/v2/":{"auth":"`+auth+`"},`+
		`"https://index.docker.io/v1/":{"username":"hub","password":"pw"}}}`)))
	require.NoError(t, creds.Add(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg"},
		Type:       corev1.SecretTypeDockercfg,
		Data:       map[string][]byte{corev1.DockerConfigKey: []byte(`{"other.example:5000":{"identitytoken":"tok"}}`)},
	}))

	got, ok := creds.Lookup("registry.example")
	require.True(t, ok)
	assert.Equal(t, imagecheck.Credential{Username: "robot", Password: "s3cret"}, got)
	got, ok = creds.Lookup("registry-1.docker.io")
	require.True(t, ok)
	assert.Equal(t, "hub", got.Username)
	got, ok = creds.Lookup("other.example:5000")
	require.True(t, ok)
	assert.Equal(t, "tok", got.IdentityToken)
	_, ok = creds.Lookup("unknown.example")
	assert.False(t, ok)
}

func TestCredentials_TheFirstSecretForAHostWins(t *testing.T) {
	var creds imagecheck.Credentials
	require.NoError(t, creds.Add(dockerConfigSecret("first", `{"auths":{"registry.example":{"username":"first","password":"a"}}}`)))
	require.NoError(t, creds.Add(dockerConfigSecret("second", `{"auths":{"registry.example":{"username":"second","password":"b"}}}`)))

	got, _ := creds.Lookup("registry.example")
	assert.Equal(t, "first", got.Username)
}

func TestCredentials_AnUnreadableSecretNamesNoValue(t *testing.T) {
	var creds imagecheck.Credentials
	err := creds.Add(dockerConfigSecret("broken", `{"auths":{"registry.example":{"auth":"s3cret-not-base64!"}}}`))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "broken")
	assert.NotContains(t, err.Error(), "s3cret")
}

func TestCredential_StringShowsNoValue(t *testing.T) {
	c := imagecheck.Credential{Username: "robot", Password: "s3cret"}

	assert.Equal(t, "Credential(2 fields set)", c.String())
}
