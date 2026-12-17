package app_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/garamsh/mvmd/controller/internal/app"
)

func validConfig() app.Config {
	return app.Config{
		RuntimeClasses:    []string{"mvmd-light", "mvmd-computer"},
		ImageCheckTimeout: 5 * time.Second,
		WebhookPort:       9443,
		CertDir:           "/etc/mvm-controller/tls",
		CertName:          "tls.crt",
		KeyName:           "tls.key",
		MetricsAddress:    "0",
		HealthAddress:     "0",
	}
}

func TestRun_RefusesAConfigurationBeforeItStarts(t *testing.T) {
	tests := []struct {
		name   string
		change func(*app.Config)
		want   string
	}{
		{"a negative limit", func(c *app.Config) { c.MaxSandboxes = -1 }, "the Sandbox limit is -1"},
		{"no RuntimeClass", func(c *app.Config) { c.RuntimeClasses = nil }, "no RuntimeClass is named"},
		{"an empty RuntimeClass", func(c *app.Config) { c.RuntimeClasses = []string{"mvmd-light", ""} }, "a RuntimeClass name is empty"},
		{"port 0", func(c *app.Config) { c.WebhookPort = 0 }, "the webhook port 0 is not a TCP port"},
		{"port 65536", func(c *app.Config) { c.WebhookPort = 65536 }, "the webhook port 65536 is not a TCP port"},
		{"no key", func(c *app.Config) { c.KeyName = "" }, "certificate directory, certificate and key"},
		{"no image check timeout", func(c *app.Config) { c.ImageCheckTimeout = 0 }, "the image check's timeout 0s is not above 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			tt.change(&cfg)

			err := app.Run(context.Background(), &rest.Config{Host: "https://127.0.0.1:1"}, cfg)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "configuration: ")
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestRun_RefusesARegistryCAFileWithNoCertificate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, []byte("not a certificate"), 0o600))
	cfg := validConfig()
	cfg.RegistryCAFile = path

	err := app.Run(context.Background(), &rest.Config{Host: "https://127.0.0.1:1"}, cfg)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "holds no PEM certificate")
}
