package machineapi_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

type node = map[string]any

// leftOut are the fields an answer always writes and a request may leave out, by schema. Every
// other field Go always writes is required.
var leftOut = map[string][]string{"Spec": {"networkPolicy", "shape"}}

func description(t *testing.T) node {
	t.Helper()
	b, err := os.ReadFile("openapi.yaml")
	require.NoError(t, err)
	var d node
	require.NoError(t, yaml.Unmarshal(b, &d))
	return d
}

// at returns the value at keys under n, or nil.
func at(n any, keys ...string) any {
	for _, k := range keys {
		m, _ := n.(node)
		n = m[k]
	}
	return n
}

// wireTypes reads the package's source: the structs with JSON fields, and the string types with the
// values of their constants.
func wireTypes(t *testing.T) (structs map[string]*ast.StructType, enums map[string][]string) {
	t.Helper()
	structs, enums = map[string]*ast.StructType{}, map[string][]string{}
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		require.NoError(t, err)
		ast.Inspect(parsed, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.TypeSpec:
				if s, ok := n.Type.(*ast.StructType); ok && slices.ContainsFunc(s.Fields.List, func(f *ast.Field) bool { return jsonTag(f) != "" }) {
					structs[n.Name.Name] = s
				}
			case *ast.ValueSpec:
				if id, ok := n.Type.(*ast.Ident); ok && len(n.Values) == 1 {
					if lit, ok := n.Values[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						v, err := strconv.Unquote(lit.Value)
						require.NoError(t, err)
						enums[id.Name] = append(enums[id.Name], v)
					}
				}
			}
			return true
		})
	}
	return structs, enums
}

func jsonTag(f *ast.Field) string {
	if f.Tag == nil {
		return ""
	}
	raw, _ := strconv.Unquote(f.Tag.Value)
	return reflect.StructTag(raw).Get("json")
}

// schemaOf is the schema a field of the Go type e has, descriptions and bounds aside.
func schemaOf(t *testing.T, e ast.Expr) node {
	t.Helper()
	switch e := e.(type) {
	case *ast.StarExpr:
		return schemaOf(t, e.X)
	case *ast.ArrayType:
		if id, ok := e.Elt.(*ast.Ident); ok && id.Name == "byte" {
			return node{"type": "string", "format": "byte"}
		}
		return node{"type": "array", "items": schemaOf(t, e.Elt)}
	case *ast.MapType:
		return node{"type": "object", "additionalProperties": schemaOf(t, e.Value)}
	case *ast.SelectorExpr:
		require.Equal(t, "Time", e.Sel.Name, "a type of another package the test does not know")
		return node{"type": "string", "format": "date-time"}
	case *ast.Ident:
		switch e.Name {
		case "string":
			return node{"type": "string"}
		case "bool":
			return node{"type": "boolean"}
		case "uint16", "uint32":
			return node{"type": "integer", "minimum": 0}
		case "uint64":
			return node{"type": "integer", "format": "int64", "minimum": 0}
		case "int64":
			return node{"type": "integer", "format": "int64"}
		case "int32":
			return node{"type": "integer", "format": "int32"}
		}
		require.True(t, ast.IsExported(e.Name), "the Go type %s the test does not know", e.Name)
		return node{"$ref": "#/components/schemas/" + e.Name}
	}
	require.FailNow(t, "a Go type the test does not know")
	return nil
}

// shape is s without what the Go types do not state. A minimum stays, as 0: an unsigned type has
// one, whatever its value.
func shape(s any) any {
	m, ok := s.(node)
	if !ok {
		return s
	}
	out := node{}
	for k, v := range m {
		switch k {
		case "description", "maximum", "pattern", "maxLength", "minLength", "maxItems", "minItems", "propertyNames", "x-extensible-enum", "x-max-bytes":
		case "minimum":
			out[k] = 0
		default:
			out[k] = shape(v)
		}
	}
	return out
}

func TestOpenAPI_DescribesTheGoTypes(t *testing.T) {
	d := description(t)
	assert.Equal(t, machineapi.Version, at(d, "info", "version"))
	assert.EqualValues(t, machineapi.SpecRelease, at(d, "info", "x-spec-release"))

	structs, enums := wireTypes(t)
	require.NotEmpty(t, structs, "no wire type found")
	require.NotEmpty(t, enums, "no enum found")
	schemas, ok := at(d, "components", "schemas").(node)
	require.True(t, ok)
	var want, got []string
	for name := range structs {
		want = append(want, name)
	}
	for name := range enums {
		want = append(want, name)
	}
	for name := range schemas {
		got = append(got, name)
	}
	require.ElementsMatch(t, want, got, "a schema for each wire type and enum, and no other")

	for name, values := range enums {
		var listed []string
		for _, v := range at(schemas, name, "x-extensible-enum").([]any) {
			listed = append(listed, v.(string))
		}
		assert.ElementsMatch(t, values, listed, "the values of %s", name)
		assert.Equal(t, "string", at(schemas, name, "type"), name)
		assert.Nil(t, at(schemas, name, "enum"), "%s is open", name)
	}
	for name, s := range structs {
		fields, always := node{}, []string{}
		for _, f := range s.Fields.List {
			field, opts, _ := strings.Cut(jsonTag(f), ",")
			require.NotEmpty(t, field, "%s has a field without a JSON name", name)
			fields[field] = schemaOf(t, f.Type)
			if opts != "omitempty" && !slices.Contains(leftOut[name], field) {
				always = append(always, field)
			}
		}
		assert.Equal(t, "object", at(schemas, name, "type"), name)
		assert.Equal(t, fields, shape(at(schemas, name, "properties")), "the properties of %s", name)
		var required []string
		list, _ := at(schemas, name, "required").([]any)
		for _, v := range list {
			required = append(required, v.(string))
		}
		assert.ElementsMatch(t, always, required, "the required properties of %s", name)
	}
}

// operation is a request of the client, by its method's name: the schemas of its JSON bodies, or
// "bytes".
type operation struct {
	call            func(context.Context, *machineapi.Client) error
	request, answer string
}

func TestOpenAPI_DescribesTheClientsOperations(t *testing.T) {
	d := description(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := &x509.Certificate{Raw: []byte("cert"), PublicKey: &key.PublicKey}
	// The names in capitals are the path parameters.
	const n, h, id = "NAME", "HOSTNAME", "EXECID"
	ops := map[string]operation{
		"Info": {func(ctx context.Context, c *machineapi.Client) error { _, err := c.Info(ctx); return err }, "", "Info"},
		"CreateMachine": {func(ctx context.Context, c *machineapi.Client) error {
			_, _, err := c.CreateMachine(ctx, n, machineapi.Spec{})
			return err
		}, "Spec", "Machine"},
		"Machine":      {func(ctx context.Context, c *machineapi.Client) error { _, err := c.Machine(ctx, n); return err }, "", "Machine"},
		"Machines":     {func(ctx context.Context, c *machineapi.Client) error { _, err := c.Machines(ctx); return err }, "", "MachineList"},
		"StartMachine": {func(ctx context.Context, c *machineapi.Client) error { _, err := c.StartMachine(ctx, n); return err }, "", "Machine"},
		"StopMachine": {func(ctx context.Context, c *machineapi.Client) error {
			_, err := c.StopMachine(ctx, n, machineapi.StopRequest{})
			return err
		}, "StopRequest", "Machine"},
		"DeleteMachine": {func(ctx context.Context, c *machineapi.Client) error { return c.DeleteMachine(ctx, n) }, "", "Machine"},
		"PutSnapshot": {func(ctx context.Context, c *machineapi.Client) error {
			_, _, err := c.PutSnapshot(ctx, n, machineapi.SnapshotRequest{})
			return err
		}, "SnapshotRequest", "Snapshot"},
		"Snapshot":       {func(ctx context.Context, c *machineapi.Client) error { _, err := c.Snapshot(ctx, n); return err }, "", "Snapshot"},
		"Snapshots":      {func(ctx context.Context, c *machineapi.Client) error { _, err := c.Snapshots(ctx); return err }, "", "SnapshotList"},
		"DeleteSnapshot": {func(ctx context.Context, c *machineapi.Client) error { return c.DeleteSnapshot(ctx, n) }, "", ""},
		"Exec": {func(ctx context.Context, c *machineapi.Client) error {
			_, err := c.Exec(ctx, n, machineapi.ExecRequest{})
			return err
		}, "ExecRequest", "ExecResult"},
		"StartExecSession": {func(ctx context.Context, c *machineapi.Client) error {
			_, err := c.StartExecSession(ctx, n, id, machineapi.ExecSessionRequest{})
			return err
		}, "ExecSessionRequest", "ExecSession"},
		"ExecOutput": {func(ctx context.Context, c *machineapi.Client) error {
			s, err := c.ExecOutput(ctx, n, id, 0)
			if err == nil {
				err = s.Close()
			}
			return err
		}, "", ""},
		"WriteExecInput": {func(ctx context.Context, c *machineapi.Client) error {
			_, err := c.WriteExecInput(ctx, n, id, machineapi.ExecInputRequest{})
			return err
		}, "ExecInputRequest", "ExecInputResult"},
		"SignalExec": {func(ctx context.Context, c *machineapi.Client) error { return c.SignalExec(ctx, n, id, 9) }, "ExecSignalRequest", ""},
		"ReadFile":   {func(ctx context.Context, c *machineapi.Client) error { _, err := c.ReadFile(ctx, n, "/f"); return err }, "", "bytes"},
		"WriteFile":  {func(ctx context.Context, c *machineapi.Client) error { return c.WriteFile(ctx, n, "/f", []byte("x")) }, "bytes", ""},
		"Events":     {func(ctx context.Context, c *machineapi.Client) error { _, err := c.Events(ctx, "1"); return err }, "", "EventPage"},
		"PutAlias": {func(ctx context.Context, c *machineapi.Client) error {
			_, _, err := c.PutAlias(ctx, h, machineapi.AliasRequest{})
			return err
		}, "AliasRequest", "Alias"},
		"Alias": {func(ctx context.Context, c *machineapi.Client) error { _, err := c.Alias(ctx, h); return err }, "", "Alias"},
		"PutSecret": {func(ctx context.Context, c *machineapi.Client) error {
			_, _, err := c.PutSecret(ctx, n, machineapi.SecretRequest{})
			return err
		}, "SecretRequest", "Secret"},
		"Secret":       {func(ctx context.Context, c *machineapi.Client) error { _, err := c.Secret(ctx, n); return err }, "", "Secret"},
		"Secrets":      {func(ctx context.Context, c *machineapi.Client) error { _, err := c.Secrets(ctx); return err }, "", "SecretList"},
		"DeleteSecret": {func(ctx context.Context, c *machineapi.Client) error { return c.DeleteSecret(ctx, n) }, "", ""},
		"GatewayKeys":  {func(ctx context.Context, c *machineapi.Client) error { _, err := c.GatewayKeys(ctx); return err }, "", "GatewayKeyList"},
		"DeleteAlias":  {func(ctx context.Context, c *machineapi.Client) error { return c.DeleteAlias(ctx, h) }, "", ""},
		"Register":     {func(ctx context.Context, c *machineapi.Client) error { _, err := c.Register(ctx, "t", nil); return err }, "RegisterRequest", "Credential"},
		"Renew": {func(ctx context.Context, c *machineapi.Client) error {
			_, err := c.Renew(ctx, key, cert, []byte("csr"))
			return err
		}, "RenewRequest", "Credential"},
	}
	var methods, listed []string
	for m := range reflect.TypeFor[*machineapi.Client]().Methods() {
		methods = append(methods, m.Name)
	}
	for name := range ops {
		listed = append(listed, name)
	}
	require.NotEmpty(t, methods)
	require.ElementsMatch(t, methods, listed, "every method of the client is an operation here")

	var request, contentType string
	var query []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, strings.TrimSuffix(machineapi.PathPrefix, "/"))
		path = strings.NewReplacer(h, "{hostname}", n, "{name}", id, "{id}").Replace(path)
		request, contentType = strings.ToLower(r.Method)+" "+path, r.Header.Get("Content-Type")
		for q := range r.URL.Query() {
			query = append(query, q)
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()
	client, err := machineapi.New(srv.URL, srv.Client())
	require.NoError(t, err)

	body := func(content any) string {
		if at(content, "application/octet-stream") != nil {
			return "bytes"
		}
		ref, _ := at(content, "application/json", "schema", "$ref").(string)
		return strings.TrimPrefix(ref, "#/components/schemas/")
	}
	paths, ok := at(d, "paths").(node)
	require.True(t, ok)
	var described, called []string
	for path, item := range paths {
		for method := range item.(node) {
			if method != "parameters" {
				described = append(described, method+" "+path)
			}
		}
	}
	for name, op := range ops {
		query = nil
		require.NoError(t, op.call(t.Context(), client), name)
		called = append(called, request)
		method, path, _ := strings.Cut(request, " ")
		o := at(paths, path, method)
		if !assert.NotNil(t, o, "%s: openapi.yaml has no %s", name, request) {
			continue
		}
		assert.Equal(t, op.request, body(at(o, "requestBody", "content")), "%s: the request body", name)
		assert.Equal(t, contentType == "application/octet-stream", op.request == "bytes", "%s: the content type %q", name, contentType)
		var successes int
		for status, response := range at(o, "responses").(node) {
			if status != "default" {
				successes++
				assert.Equal(t, op.answer, body(at(response, "content")), "%s: the answer of %s", name, status)
			}
		}
		assert.NotZero(t, successes, "%s: no success status", name)
		var params []string
		for _, level := range []any{at(paths, path, "parameters"), at(o, "parameters")} {
			list, _ := level.([]any)
			for _, p := range list {
				if at(p, "in") == "query" {
					params = append(params, at(p, "name").(string))
				}
			}
		}
		assert.ElementsMatch(t, query, params, "%s: the query parameters", name)
	}
	assert.ElementsMatch(t, called, described, "openapi.yaml has the client's operations and no other")
}

// The patterns and bounds the description states are those the checks apply.
func TestOpenAPI_StatesTheBoundsTheChecksApply(t *testing.T) {
	d := description(t)
	schemas := at(d, "components", "schemas")
	property := func(schema, name, key string) any { return at(schemas, schema, "properties", name, key) }
	matches := func(schema, name, v string) bool {
		return regexp.MustCompile(property(schema, name, "pattern").(string)).MatchString(v)
	}
	valid := func() machineapi.Spec {
		return machineapi.Spec{
			Image: "r.test/a@sha256:" + strings.Repeat("0", 64), CPU: 1, MemoryBytes: 1, RootDiskBytes: 1,
		}
	}
	require.NoError(t, valid().Check())

	for _, v := range []string{"a", "a-1", strings.Repeat("a", 63), strings.Repeat("a", 64), "", "-a", "a-", "A", "a.b"} {
		assert.Equal(t, machineapi.CheckName(v) == nil, matches("Volume", "name", v), "the name %q", v)
	}
	for _, v := range []string{valid().Image, "r.test/a:latest", "a b@sha256:" + strings.Repeat("0", 64)} {
		s := valid()
		s.Image = v
		assert.Equal(t, s.Check() == nil, matches("Spec", "image", v), "the image %q", v)
	}
	for _, v := range []string{"/a", "/a/b", "/", "a", "/a/", "//a"} {
		assert.Equal(t, machineapi.CheckPath(v) == nil, matches("File", "path", v), "the path %q", v)
	}
	assert.EqualValues(t, machineapi.MaxServiceName, property("Service", "name", "maxLength"))
	assert.EqualValues(t, machineapi.MaxExecSeconds, property("ExecRequest", "timeoutSeconds", "maximum"))
	assert.EqualValues(t, machineapi.MaxSessionSeconds, property("ExecSessionRequest", "timeoutSeconds", "maximum"))
	assert.EqualValues(t, machineapi.MaxSessionInput, property("ExecInputRequest", "offset", "maximum"))
	assert.EqualValues(t, machineapi.MaxGraceSeconds, property("StopRequest", "graceSeconds", "maximum"))
	files := func(n int, mode uint32) error {
		s := valid()
		for i := range n {
			s.Files = append(s.Files, machineapi.File{Path: "/f" + strconv.Itoa(i), Mode: mode})
		}
		return s.Check()
	}
	count, mode := property("Spec", "files", "maxItems").(int), uint32(property("File", "mode", "maximum").(int))
	assert.NoError(t, files(count, mode))
	assert.Error(t, files(count+1, mode))
	assert.Error(t, files(1, mode+1))

	host := regexp.MustCompile(at(schemas, "Spec", "properties", "gatewayHosts", "items", "pattern").(string))
	long := strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", 61)
	// The pattern cannot state a last label of digits alone or a port above 65535, which the
	// description does; every other host it and the check judge alike.
	for _, v := range []string{"a.test", "a", "*.a.test", "a.test:1", "a.test:65535", "*." + long + ":65535", long,
		"", "*", "*.", "A.test", "a..test", "-a.test", "a.test:", "a.test:0", "a.test:01", "a.test:x", "**.a.test", "a.*.test", "192.0.2.1:443"} {
		assert.Equal(t, machineapi.CheckGatewayHost(v) == nil, host.MatchString(v) && !strings.HasPrefix(v, "192."), "the gateway host %q", v)
	}
	assert.Len(t, "*."+long+":65535", at(schemas, "Spec", "properties", "gatewayHosts", "items", "maxLength").(int), "the longest host the check takes")
	assert.Error(t, machineapi.CheckGatewayHost("a"+long), "a name above 253 characters")
	assert.Error(t, machineapi.CheckGatewayHost("a.test:65536"), "a port above 65535")
	placeholder := regexp.MustCompile(property("SecretBinding", "placeholder", "pattern").(string))
	assert.EqualValues(t, machineapi.MaxPlaceholder, property("SecretBinding", "placeholder", "maxLength"))
	gateway := func(hosts []string, bindings []machineapi.SecretBinding) error {
		s := valid()
		s.GatewayHosts, s.SecretBindings = hosts, bindings
		return s.Check()
	}
	for _, v := range []string{"T", "{{token}}", strings.Repeat("~", machineapi.MaxPlaceholder), "", "a b", "a\tb", "é", strings.Repeat("~", machineapi.MaxPlaceholder+1)} {
		assert.Equal(t, gateway(nil, []machineapi.SecretBinding{{Placeholder: v, Secret: "s"}}) == nil, placeholder.MatchString(v), "the placeholder %q", v)
	}
	var hosts []string
	var bindings []machineapi.SecretBinding
	for i := range property("Spec", "gatewayHosts", "maxItems").(int) + 1 {
		hosts = append(hosts, "h"+strconv.Itoa(i)+".test")
	}
	for i := range property("Spec", "secretBindings", "maxItems").(int) + 1 {
		bindings = append(bindings, machineapi.SecretBinding{Placeholder: "<" + strconv.Itoa(i) + ">", Secret: "s"})
	}
	assert.NoError(t, gateway(hosts[:len(hosts)-1], bindings[:len(bindings)-1]))
	assert.Error(t, gateway(hosts, nil))
	assert.Error(t, gateway(nil, bindings))
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	gk := machineapi.NewGatewayKey(priv.PublicKey().Bytes())
	secret := func(value string, hosts []string) error {
		r, err := machineapi.SealSecret(gk, "garam", "s", machineapi.SecretRequest{Hosts: hosts}, []byte(value), nil)
		require.NoError(t, err)
		return r.Check()
	}
	// The bound of a sealed value's plaintext counts bytes, which a JSON Schema maxLength, counting
	// characters, cannot state, and it bounds the plaintext and not the base64 that holds its seal.
	assert.Nil(t, property("SecretRequest", "sealed", "maxLength"), "no bound in characters")
	most := property("SecretRequest", "sealed", "x-max-bytes").(int)
	assert.EqualValues(t, machineapi.MaxSecretBytes, most)
	assert.NoError(t, secret(strings.Repeat("v", most), hosts[:property("SecretRequest", "hosts", "maxItems").(int)]))
	assert.Error(t, secret(strings.Repeat("v", most+1), hosts[:1]))
	assert.Error(t, secret("v", hosts))
	assert.Error(t, secret("", hosts[:1]), "a seal of nothing")
	assert.Error(t, secret("v", nil), "minItems 1")
	keyID := regexp.MustCompile(property("SecretRequest", "keyId", "pattern").(string))
	for _, v := range []string{gk.ID, strings.ToUpper(gk.ID), gk.ID[1:], gk.ID + "0", ""} {
		r, err := machineapi.SealSecret(gk, "garam", "s", machineapi.SecretRequest{Hosts: hosts[:1]}, []byte("v"), nil)
		require.NoError(t, err)
		r.KeyID = v
		assert.Equal(t, r.Check() == nil, keyID.MatchString(v), "the keyId %q", v)
	}
	for _, f := range []string{"appId", "installationId"} {
		assert.EqualValues(t, sealed.MaxJSONInteger, property("GitHubApp", f, "maximum"), f)
	}
	app := func(id int64) error {
		r, err := machineapi.SealSecret(gk, "garam", "s", machineapi.SecretRequest{Hosts: hosts[:1], Provider: machineapi.ProviderGitHubApp,
			GitHubApp: &machineapi.GitHubApp{AppID: id, InstallationID: id}}, []byte("v"), nil)
		require.NoError(t, err)
		return r.Check()
	}
	assert.NoError(t, app(sealed.MaxJSONInteger))
	assert.Error(t, app(sealed.MaxJSONInteger+1))
}
