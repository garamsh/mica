package config_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"

	"github.com/garamsh/mvmd/lib/init/apply"
	"github.com/garamsh/mvmd/lib/init/config"
	"github.com/garamsh/mvmd/lib/init/store"
)

// proxyDoc is a host that runs hostd and mvm-proxy.
func proxyDoc(t *testing.T) string {
	cert, _, _ := throwaway(t)
	return `apiVersion: mvmd.garam.sh/v1alpha1
kind: NodeConfig
metadata:
  name: host-1
spec:
  services:
    - name: mvm-hostd
      binary: /bin/mvm-hostd
      args: ["--listen=0.0.0.0:7443"]
  dataDisk:
    label: NARUDATA
    mountPoint: /var/lib/naru
  proxy:
    listen: ["0.0.0.0:443", "192.168.0.40:8443"]
    routeMaxAge: 30m
    certificate: |
` + indent(cert) + `  files:
    - path: /run/mvm-proxy/zone.key
      mode: "0600"
      content: not-a-real-key
      owner: {uid: 6003, gid: 6003}
`
}

func TestParse_ProxyRunsNaruProxyAsItsUserAbleToBindPort443(t *testing.T) {
	cfg, err := config.Parse([]byte(proxyDoc(t)))
	require.NoError(t, err)

	p := service(t, cfg, "mvm-proxy")
	assert.Equal(t, "/bin/mvm-proxy", p.Binary)
	assert.Equal(t, []string{
		"--listen=0.0.0.0:443,192.168.0.40:8443", "--cert=/run/mvm-proxy/zone.crt", "--key=/run/mvm-proxy/zone.key",
		"--routes-file=/var/lib/naru/proxy-routes/routes.json", "--revision-file=/run/mvm-proxy/revision",
		"--health-addr=127.0.0.1:7480", "--redirect-listen=0.0.0.0:80", "--route-max-age=30m",
	}, p.Args)
	h := service(t, cfg, "mvm-hostd")
	assert.Subset(t, h.Args, []string{"--proxy-health-addr=127.0.0.1:7480", "--proxy-tls-port=443", "--proxy-route-max-age=30m"},
		"hostd asks the proxy's health, redirects a proxy exposure's 443 to the first wildcard listener's port, and reports the proxy's max age")
	assert.Equal(t, &config.User{UID: 6003, GID: 6003}, p.User)
	assert.True(t, p.BindLowPorts)
	assert.Equal(t, uint64(2*4096+1024), p.OpenFiles, "two descriptors for each connection the proxy holds, and room for the rest")
	assert.Equal(t, []config.Dir{
		{Path: "/run/mvm-proxy", Mode: "0755", UID: 6003, GID: 6003},
		{Path: "/var/lib/naru/proxy-routes", Mode: "0750", UID: 0, GID: 6003},
	}, p.Dirs, "the proxy writes its revision in its own directory and reads the routes hostd writes in its group")
	assert.Empty(t, p.RestartOnChange, "the proxy reads its pair again every --reload-interval, so a renewed pair needs no restart (#1055)")
	crt := file(t, cfg, config.ProxyCertFile)
	assert.Contains(t, crt.Content, "BEGIN CERTIFICATE")
	assert.Empty(t, crt.Restart, "an apply that renews the pair rewrites the two files and restarts nothing (#1055)")

	dumped, err := yaml.Dump(cfg)
	require.NoError(t, err)
	again, err := config.Parse(dumped)
	require.NoError(t, err)
	redumped, err := yaml.Dump(again)
	require.NoError(t, err)
	assert.Equal(t, string(dumped), string(redumped), "a stored configuration parses to itself")
}

func TestParse_ProxyListensOn443WhenNoAddressIsGiven(t *testing.T) {
	doc := strings.Replace(proxyDoc(t), `    listen: ["0.0.0.0:443", "192.168.0.40:8443"]`+"\n", "", 1)
	doc = strings.Replace(doc, "    routeMaxAge: 30m\n", "", 1)
	cfg, err := config.Parse([]byte(doc))
	require.NoError(t, err)
	args := service(t, cfg, "mvm-proxy").Args
	assert.Contains(t, args, "--listen=0.0.0.0:443")
	for _, a := range append(args, service(t, cfg, "mvm-hostd").Args...) {
		assert.NotContains(t, a, "route-max-age", "the proxy's own default, which hostd's is too")
	}
}

func TestParse_ProxyRedirectsAProxyExposuresTLSToTheFirstWildcardListener(t *testing.T) {
	doc := strings.Replace(proxyDoc(t), `["0.0.0.0:443", "192.168.0.40:8443"]`, `["192.168.0.40:8443", "0.0.0.0:9443", "0.0.0.0:10443"]`, 1)
	cfg, err := config.Parse([]byte(doc))
	require.NoError(t, err)
	assert.Contains(t, service(t, cfg, "mvm-hostd").Args, "--proxy-tls-port=9443",
		"not the first entry, whose address the redirect does not reach, but the first on 0.0.0.0")
}

func TestParse_ProxyRefuses(t *testing.T) {
	tests := []struct{ name, from, to, field string }{
		{"listen not an address", `"192.168.0.40:8443"`, `"proxy.example:8443"`, "spec.proxy.listen[1]"},
		{"listen on the redirect's port", `"192.168.0.40:8443"`, `"192.168.0.40:80"`, "spec.proxy.listen[1]"},
		{"listen on no wildcard address", `"0.0.0.0:443"`, `"192.168.0.41:443"`, "spec.proxy.listen"},
		{"listen on the IPv6 wildcard alone", `"0.0.0.0:443"`, `"[::]:443"`, "spec.proxy.listen"},
		{"certificate not PEM", "-----BEGIN CERTIFICATE-----", "-----BEGIN NOTHING-----", "spec.proxy.certificate"},
		{"route max age not a duration", "routeMaxAge: 30m", "routeMaxAge: soon", "spec.proxy.routeMaxAge"},
		{"route max age not positive", "routeMaxAge: 30m", "routeMaxAge: 0s", "spec.proxy.routeMaxAge"},
		{"route max age above a day", "routeMaxAge: 30m", "routeMaxAge: 24h1s", "spec.proxy.routeMaxAge"},
		{"no hostd", "    - name: mvm-hostd\n      binary: /bin/mvm-hostd", "    - name: other\n      binary: /bin/other", "spec.proxy"},
		{"key file missing", "- path: /run/mvm-proxy/zone.key", "- path: /run/mvm-proxy/other.key", "spec.proxy"},
		{"key file readable by others", `mode: "0600"`, `mode: "0644"`, "spec.files[0].mode"},
		{"key file not the proxy's", "owner: {uid: 6003, gid: 6003}", "owner: {uid: 6002, gid: 6002}", "spec.files[0].owner"},
	}
	doc := proxyDoc(t)
	_, err := config.Parse([]byte(doc))
	require.NoError(t, err, "the control: the document the cases change is accepted")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Contains(t, doc, tt.from)
			_, err := config.Parse([]byte(strings.Replace(doc, tt.from, tt.to, 1)))
			require.Error(t, err)
			assert.Contains(t, fields(t, err), tt.field)
		})
	}
}

func TestParse_BindLowPortsNeedsAUser(t *testing.T) {
	doc := proxyDoc(t)
	withUser := strings.Replace(doc, "      args: [\"--listen=0.0.0.0:7443\"]", "      args: [\"--listen=0.0.0.0:7443\"]\n      user: {uid: 7000, gid: 7000}\n      bindLowPorts: true", 1)
	_, err := config.Parse([]byte(withUser))
	require.NoError(t, err, "control: a user's service may bind a low port")
	asRoot := strings.Replace(doc, "      args: [\"--listen=0.0.0.0:7443\"]", "      args: [\"--listen=0.0.0.0:7443\"]\n      bindLowPorts: true", 1)
	_, err = config.Parse([]byte(asRoot))
	require.Error(t, err)
	assert.Contains(t, fields(t, err), "spec.services[0].bindLowPorts")
}

func TestService_EqualSeesBindLowPorts(t *testing.T) {
	a := config.Service{Name: "x", Binary: "/bin/x", User: &config.User{UID: 7000, GID: 7000}}
	b := a
	assert.True(t, a.Equal(b), "control")
	b.BindLowPorts = true
	assert.False(t, a.Equal(b))
	c := a
	c.OpenFiles = 100
	assert.False(t, a.Equal(c), "the open-file limit")
}

func TestParse_OpenFilesIsBounded(t *testing.T) {
	doc := proxyDoc(t)
	set := func(n string) string {
		return strings.Replace(doc, "      args: [\"--listen=0.0.0.0:7443\"]", "      args: [\"--listen=0.0.0.0:7443\"]\n      openFiles: "+n, 1)
	}
	_, err := config.Parse([]byte(set("1048576")))
	require.NoError(t, err, "control: the kernel's default nr_open")
	_, err = config.Parse([]byte(set("1048577")))
	require.Error(t, err)
	assert.Contains(t, fields(t, err), "spec.services[0].openFiles")
}

func TestParse_TheProxyServiceAndCertificateGoWithTheSection(t *testing.T) {
	first, err := config.Parse([]byte(proxyDoc(t)))
	require.NoError(t, err)
	dumped, err := yaml.Dump(first)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, yaml.Load(dumped, &doc))
	delete(doc["spec"].(map[string]any), "proxy")
	var files []any
	for _, f := range doc["spec"].(map[string]any)["files"].([]any) {
		if f.(map[string]any)["path"] != config.ProxyKeyFile {
			files = append(files, f)
		}
	}
	doc["spec"].(map[string]any)["files"] = files
	rest, err := yaml.Dump(doc)
	require.NoError(t, err)
	require.Contains(t, string(rest), "mvm-proxy", "the stored document still holds what the section derived")

	cfg, err := config.Parse(rest)
	require.NoError(t, err)
	assert.Len(t, cfg.Spec.Services, 1)
	assert.Equal(t, "mvm-hostd", cfg.Spec.Services[0].Name)
	for _, a := range cfg.Spec.Services[0].Args {
		assert.NotContains(t, a, "--proxy-", "hostd's proxy flags go with the section")
	}
	assert.Empty(t, cfg.Spec.Files)
}

// applyRig is the apply engine over fakes that record what an apply restarted and wrote,
// and do nothing else.
type applyRig struct {
	engine    *apply.Engine
	restarted []string
	written   []string
}

func newApplyRig(t *testing.T, doc string) *applyRig {
	t.Helper()
	cfg, err := config.Parse([]byte(doc))
	require.NoError(t, err)
	r := &applyRig{}
	r.engine = apply.New(apply.Deps{Store: r, Services: r, Files: r, Time: r, Routes: r, Registries: r, API: r},
		store.Stored{Revision: 1, Config: cfg})
	return r
}

func (r *applyRig) Save(store.Stored) error { return nil }
func (r *applyRig) Start(s config.Service) error {
	r.restarted = append(r.restarted, s.Name)
	return nil
}
func (r *applyRig) Stop(string)         {}
func (r *applyRig) Restart(name string) { r.restarted = append(r.restarted, name) }
func (r *applyRig) ReplaceFile(f config.File) error {
	r.written = append(r.written, f.Path)
	return nil
}
func (r *applyRig) ConfigureTime([]string)            {}
func (r *applyRig) AddRoute(config.Route) error       { return nil }
func (r *applyRig) DeleteRoute(config.Route) error    { return nil }
func (r *applyRig) WriteRegistries(config.Spec) error { return nil }
func (r *applyRig) Reload(config.API) error           { return nil }

// actions lists the result's actions as "<action> <target>".
func actions(res apply.Result) []string {
	var out []string
	for _, a := range res.Actions {
		out = append(out, a.Action+" "+a.Target)
	}
	return out
}

func TestApply_RenewingTheZonePairRewritesTheTwoFilesAndRestartsNothing(t *testing.T) {
	r := newApplyRig(t, proxyDoc(t))
	renewed, _, _ := throwaway(t)

	res, err := r.engine.Apply(apply.Request{Revision: 1, Mode: apply.NoReboot, Patch: map[string]any{
		"spec": map[string]any{
			"proxy": map[string]any{"certificate": renewed},
			"files": []any{map[string]any{"path": config.ProxyKeyFile, "content": "a renewed key"}},
		},
	}})
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"store config", "write-file " + config.ProxyCertFile, "write-file " + config.ProxyKeyFile},
		actions(res), "an apply that changes only the pair rewrites both files and restarts no service: the proxy reads its pair again every --reload-interval (#1055)")
	assert.ElementsMatch(t, []string{config.ProxyCertFile, config.ProxyKeyFile}, r.written)
}

func TestApply_ChangingAProxyFlagStillRestartsTheProxy(t *testing.T) {
	r := newApplyRig(t, proxyDoc(t))

	res, err := r.engine.Apply(apply.Request{Revision: 1, Mode: apply.NoReboot, Patch: map[string]any{
		"spec": map[string]any{"proxy": map[string]any{"routeMaxAge": "45m"}},
	}})
	require.NoError(t, err)

	assert.Contains(t, actions(res), "restart "+config.ProxyService, "a flag change reaches the proxy through a restart, which dropping the pair's restarts leaves in place (#1055)")
	assert.Empty(t, r.written, "a flag change writes no file")
}
