package plugin_test

import (
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/plugin"
)

// jsonNames is the JSON names of t's fields.
func jsonNames(t reflect.Type) []string {
	var names []string
	for f := range t.Fields() {
		names = append(names, strings.Split(f.Tag.Get("json"), ",")[0])
	}
	slices.Sort(names)
	return names
}

func keys(m map[string]any) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

func TestSchema_NamesEveryFieldOfTheGoTypes(t *testing.T) {
	var s struct {
		Required   []string       `json:"required"`
		Properties map[string]any `json:"properties"`
		Defs       map[string]struct {
			Required   []string       `json:"required"`
			Properties map[string]any `json:"properties"`
		} `json:"$defs"`
	}
	require.NoError(t, json.Unmarshal(plugin.Schema, &s))
	assert.Equal(t, jsonNames(reflect.TypeFor[plugin.Config]()), keys(s.Properties))
	assert.Equal(t, jsonNames(reflect.TypeFor[plugin.Base]()), keys(s.Defs["base"].Properties))
	assert.Equal(t, jsonNames(reflect.TypeFor[plugin.Requirements]()), keys(s.Defs["requires"].Properties))
	assert.Equal(t, jsonNames(reflect.TypeFor[plugin.Feature]()), keys(s.Defs["feature"].Properties))
	for _, r := range s.Required {
		assert.Contains(t, s.Properties, r)
	}
}

func TestTag(t *testing.T) {
	b := plugin.Base{OSID: "debian", OSVersionID: "12", Architecture: "amd64"}
	assert.Equal(t, "1.6.3-debian-12-amd64", plugin.Tag("1.6.3", b))
	b.OSVersionID = "24.04 LTS"
	assert.Equal(t, "1.0.0-debian-24.04_LTS-amd64", plugin.Tag("1.0.0", b))
	assert.Equal(t, "_x-ubuntu--arm64", plugin.Tag("+x", plugin.Base{OSID: "ubuntu", Architecture: "arm64"}))
}

func TestRepository(t *testing.T) {
	assert.Equal(t, "registry.garam.sh/mica/plugins/node", plugin.Repository(plugin.DefaultRepositoryPrefix, "node"))
	assert.Equal(t, "ghcr.io/acme/plugins/docker", plugin.Repository("ghcr.io/acme/plugins/", "docker"))
	b := plugin.Base{OSID: "debian", OSVersionID: "12", Architecture: "amd64"}
	assert.Equal(t, "registry.garam.sh/mica/plugins/go:1.2.0-debian-12-amd64",
		plugin.Repository(plugin.DefaultRepositoryPrefix, "go")+":"+plugin.Tag("1.2.0", b))
}

// The schema's pattern takes the addresses ValidListen takes.
func TestValidListen(t *testing.T) {
	var s struct {
		Properties struct {
			Listens struct {
				Items struct {
					Pattern string `json:"pattern"`
				} `json:"items"`
			} `json:"listens"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(plugin.Schema, &s))
	require.NotEmpty(t, s.Properties.Listens.Items.Pattern)
	pattern := regexp.MustCompile(s.Properties.Listens.Items.Pattern)
	for address, want := range map[string]bool{
		"tcp:1": true, "tcp:6080": true, "tcp:9999": true, "tcp:10000": true, "tcp:59999": true, "tcp:64999": true, "tcp:65499": true, "tcp:65529": true, "tcp:65535": true, "unix:/run/docker.sock": true,
		"tcp:0": false, "tcp:65536": false, "tcp:65540": false, "tcp:65600": false, "tcp:66000": false, "tcp:70000": false, "tcp:99999": false, "tcp:100000": false, "tcp:": false, "tcp:127.0.0.1:5900": false, "6080": false,
		"udp:53": false, "unix:run/x.sock": false, "unix:/a b": false, "tcp:6080\n": false, "": false,
	} {
		assert.Equal(t, want, plugin.ValidListen(address), "%q", address)
		assert.Equal(t, want, pattern.MatchString(address), "the schema's pattern on %q", address)
	}
}

func TestNameServices(t *testing.T) {
	assert.Equal(t, []plugin.Service{
		{Name: "Xvfb", Argv: []string{"/usr/bin/Xvfb", ":1"}},
		{Name: "service-2", Argv: []string{"/opt/Xvfb"}},
		{Name: "service-3", Argv: []string{"/opt/a+b"}},
	}, plugin.NameServices([]string{"/usr/bin/Xvfb :1", " ", "/opt/Xvfb", "/opt/a+b"}))
}

func TestConfig_GuestServices(t *testing.T) {
	var c plugin.Config
	require.NoError(t, json.Unmarshal([]byte(`{
		"services": ["/usr/bin/plain", "/usr/bin/named -x", "/usr/bin/pointerd", "/usr/bin/keyd", "/usr/bin/newer"],
		"drivers": [{"kind": "pointer/v1alpha1", "service": "pointerd"}, {"kind": "keyboard/v1alpha1", "service": "keyd"}],
		"restart": {"named": "always", "keyd": "on-failure", "newer": "unless-stopped"}
	}`), &c))
	services, unknown := c.GuestServices()
	policies := map[string]plugin.RestartPolicy{}
	for _, s := range services {
		policies[s.Name] = s.Restart
	}
	assert.Equal(t, map[string]plugin.RestartPolicy{
		"plain": plugin.RestartNo, "named": plugin.RestartAlways,
		"pointerd": plugin.RestartAlways, "keyd": plugin.RestartOnFailure, "newer": plugin.RestartNo,
	}, policies)
	assert.Equal(t, []string{"/usr/bin/named", "-x"}, services[1].Argv)
	assert.Equal(t, []string{`service newer is not started again when it ends: the restart policy "unless-stopped" is not known`}, unknown)
}

// The schema takes the policies that are known.
func TestRestartPolicy_Known(t *testing.T) {
	var s struct {
		Properties struct {
			Restart struct {
				AdditionalProperties struct {
					Enum []plugin.RestartPolicy `json:"enum"`
				} `json:"additionalProperties"`
			} `json:"restart"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(plugin.Schema, &s))
	assert.Equal(t, []plugin.RestartPolicy{plugin.RestartNo, plugin.RestartOnFailure, plugin.RestartAlways}, s.Properties.Restart.AdditionalProperties.Enum)
	for _, p := range s.Properties.Restart.AdditionalProperties.Enum {
		assert.True(t, p.Known(), p)
	}
	assert.False(t, plugin.RestartPolicy("").Known())
}
