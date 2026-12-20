package image_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/garamsh/mvmd/daemon/internal/image"
)

func TestRegistryCredential_IsNeverPrinted(t *testing.T) {
	c := image.RegistryCredential{Username: "org", Password: "pw-secret", IdentityToken: "tok-secret"}
	creds := image.RegistryCredentials{"registry.example": c}
	for _, form := range []string{"%v", "%+v", "%s", "%#v"} {
		for _, v := range []any{c, creds} {
			out := fmt.Sprintf(form, v)
			assert.NotContains(t, out, "pw-secret", form)
			assert.NotContains(t, out, "tok-secret", form)
		}
	}
	var out bytes.Buffer
	slog.New(slog.NewTextHandler(&out, nil)).Info("pull", "credential", c, "credentials", creds)
	assert.Contains(t, out.String(), "pull", "control: the line was written")
	assert.NotContains(t, out.String(), "pw-secret")
}

func TestRegistryCredentials_RideTheContextAndSurviveItsDetachment(t *testing.T) {
	creds := image.RegistryCredentials{"registry.example": {Username: "org", Password: "p"}}
	ctx, cancel := context.WithCancel(image.WithRegistryCredentials(context.Background(), creds))
	assert.Equal(t, creds, image.RegistryCredentialsFrom(ctx))
	cancel()
	assert.Equal(t, creds, image.RegistryCredentialsFrom(context.WithoutCancel(ctx)), "a pull's goroutine keeps them")
	assert.Nil(t, image.RegistryCredentialsFrom(context.Background()))
	assert.Nil(t, image.RegistryCredentialsFrom(image.WithRegistryCredentials(context.Background(), nil)))
}

// A credential's hash is bound to the repository: the same credential for another repository, or
// another registry, hashes otherwise.
func TestRegistryCredentials_HashIsBoundToTheRepository(t *testing.T) {
	creds := image.RegistryCredentials{"registry.example": {Username: "u", Password: "p"}}
	a := creds.HashFor("registry.example/org/a")
	assert.NotEmpty(t, a)
	assert.Equal(t, a, creds.HashFor("registry.example/org/a"))
	assert.NotEqual(t, a, creds.HashFor("registry.example/org/b"))
	assert.Empty(t, creds.HashFor("other.example/org/a"))
}
