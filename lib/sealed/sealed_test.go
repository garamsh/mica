package sealed_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/sealed"
)

// The pair openssl 4.1.1 wrote with genpkey -algorithm X25519 and pkey -pubout.
const (
	opensslPrivate = "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VuBCIEIFjE0GvubQ9eT53qK8CzEdHHO0aK8DcC6h0TfoiJtyV3\n-----END PRIVATE KEY-----\n"
	opensslPublic  = "-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VuAyEA8Y+WL/6DwPzihsEeMwv6SrrjSIHcXUW6qZsVlwqdmTk=\n-----END PUBLIC KEY-----\n"
)

func pair(t *testing.T) (*ecdh.PrivateKey, []byte) {
	t.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	return priv, priv.PublicKey().Bytes()
}

func TestParse_ReadsThePairOpensslWrites(t *testing.T) {
	priv, err := sealed.ParsePrivateKey([]byte(opensslPrivate))
	require.NoError(t, err)
	pub, err := sealed.ParsePublicKey([]byte(opensslPublic))
	require.NoError(t, err)
	assert.Equal(t, priv.PublicKey().Bytes(), pub, "the public key is the private key's")
}

func TestParse_RefusesWhatIsNoX25519KeyOfItsKind(t *testing.T) {
	_, err := sealed.ParsePublicKey([]byte(opensslPrivate))
	assert.Error(t, err, "a private key is no public key")
	_, err = sealed.ParsePrivateKey([]byte(opensslPublic))
	assert.Error(t, err, "a public key is no private key")
	p256, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(p256.PublicKey())
	require.NoError(t, err)
	_, err = sealed.ParsePublicKey(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	assert.ErrorContains(t, err, "not an X25519", "a P-256 key is refused")
	der, err = x509.MarshalPKCS8PrivateKey(p256)
	require.NoError(t, err)
	_, err = sealed.ParsePrivateKey(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	assert.ErrorContains(t, err, "not an X25519")
	_, err = sealed.ParsePublicKey([]byte("no PEM"))
	assert.Error(t, err)
}

func TestKeyID_IsTheSHA256OfThePublicKeyInHex(t *testing.T) {
	pub, err := sealed.ParsePublicKey([]byte(opensslPublic))
	require.NoError(t, err)
	sum := sha256.Sum256(pub)
	id := sealed.KeyID(pub)
	assert.Equal(t, hex.EncodeToString(sum[:]), id)
	assert.True(t, sealed.IsKeyID(id))
	assert.False(t, sealed.IsKeyID(strings.ToUpper(id)), "upper case is not the form")
	assert.False(t, sealed.IsKeyID(id[1:]), "nor is a shorter one")
}

func TestOpen_OpensWhatSealSealedUnderTheSameInfoAndKeyOnly(t *testing.T) {
	priv, pub := pair(t)
	other, _ := pair(t)
	info := []byte("info")
	s, err := sealed.Seal(pub, info, []byte("the value"))
	require.NoError(t, err)
	got, err := sealed.Open(priv, info, s)
	require.NoError(t, err)
	assert.Equal(t, "the value", string(got))

	_, err = sealed.Open(priv, []byte("info2"), s)
	assert.ErrorIs(t, err, sealed.ErrNotOpened, "another info")
	_, err = sealed.Open(other, info, s)
	assert.ErrorIs(t, err, sealed.ErrNotOpened, "another key")
	raw, err := base64.StdEncoding.DecodeString(s)
	require.NoError(t, err)
	raw[len(raw)-1] ^= 1
	_, err = sealed.Open(priv, info, base64.StdEncoding.EncodeToString(raw))
	assert.ErrorIs(t, err, sealed.ErrNotOpened, "a changed byte")
	_, err = sealed.Open(priv, info, "not base64!")
	assert.ErrorIs(t, err, sealed.ErrNotOpened)
	_, err = sealed.Open(priv, info, s[:8]+"\n"+s[8:])
	assert.ErrorIs(t, err, sealed.ErrNotOpened, "the seal spelled with a newline, which has one spelling only")
	assert.NotContains(t, sealed.ErrNotOpened.Error(), "the value")
}

func TestSeal_IsTheEncapsulatedKeyAndTheCiphertext(t *testing.T) {
	_, pub := pair(t)
	s, err := sealed.Seal(pub, nil, []byte("12345"))
	require.NoError(t, err)
	raw, err := base64.StdEncoding.DecodeString(s)
	require.NoError(t, err)
	assert.Len(t, raw, sealed.Overhead+5)
	assert.NoError(t, sealed.CheckForm(s, 5))
	assert.ErrorContains(t, sealed.CheckForm(s, 4), "more than 4 bytes")
	_, err = sealed.Seal(pub[:31], nil, []byte("x"))
	assert.Error(t, err, "a public key of 31 bytes")
}

func TestCheckForm_RefusesWhatCannotBeASealedValue(t *testing.T) {
	for what, s := range map[string]string{
		"not base64":             "%%%",
		"base64 with no padding": strings.TrimRight(base64.StdEncoding.EncodeToString(make([]byte, sealed.Overhead+2)), "="),
		"base64 of a URL":        base64.URLEncoding.EncodeToString([]byte{0xfb, 0xff, 0xfe}) + strings.Repeat("A", 64),
		"no plaintext":           base64.StdEncoding.EncodeToString(make([]byte, sealed.Overhead)),
		"base64 with a newline":  base64.StdEncoding.EncodeToString(make([]byte, sealed.Overhead+3)) + "\n",
		"base64 with a CR":       "\r" + base64.StdEncoding.EncodeToString(make([]byte, sealed.Overhead+3)),
	} {
		assert.Error(t, sealed.CheckForm(s, 100), what)
	}
	assert.NoError(t, sealed.CheckForm(base64.StdEncoding.EncodeToString(make([]byte, sealed.Overhead+1)), 100), "control: one byte sealed")
}

func TestInfo_IsTheLabelAZeroByteAndTheCanonicalFields(t *testing.T) {
	f := sealed.Fields{Caller: "garam", Name: "anthropic", Hosts: []string{"b.example", "a.example:8443"}, Query: true,
		Provider: "oauthRefresh", OAuthRefresh: &sealed.OAuthRefresh{TokenURL: "https://idp.example/token", ClientID: "c", ClientAuth: "client_secret_post", Scope: "read write"},
		GitHubApp: &sealed.GitHubApp{AppID: 1, InstallationID: 2}}
	assert.Equal(t, sealed.ValueLabel+"\x00"+
		`{"body":false,"caller":"garam","hosts":["a.example:8443","b.example"],"name":"anthropic",`+
		`"oauthRefresh":{"clientAuth":"client_secret_post","clientId":"c","scope":"read write","tokenUrl":"https://idp.example/token"},`+
		`"provider":"oauthRefresh","query":true}`,
		string(infoOf(t, f, sealed.ValueLabel)), "hosts sorted, and a githubApp bound only for its provider")
	assert.NotEqual(t, infoOf(t, f, sealed.ValueLabel), infoOf(t, f, sealed.ClientSecretLabel), "the label is part of it")

	app := sealed.Fields{Caller: "garam", Name: "gh", Hosts: []string{"api.github.com"}, Provider: "githubApp",
		GitHubApp: &sealed.GitHubApp{AppID: sealed.MaxJSONInteger, InstallationID: 7, API: "https://ghe.example/api/v3"}}
	assert.Equal(t, sealed.ValueLabel+"\x00"+
		`{"body":false,"caller":"garam","githubApp":{"api":"https://ghe.example/api/v3","appId":9007199254740991,"installationId":7},`+
		`"hosts":["api.github.com"],"name":"gh","provider":"githubApp","query":false}`,
		string(infoOf(t, app, sealed.ValueLabel)))
	fixed := sealed.Fields{Caller: "garam", Name: "k", Hosts: []string{"x.example"}}
	assert.Equal(t, sealed.ValueLabel+"\x00"+`{"body":false,"caller":"garam","hosts":["x.example"],"name":"k","provider":"fixed","query":false}`,
		string(infoOf(t, fixed, sealed.ValueLabel)), "no provider is fixed")
}

func TestInfo_EachBoundFieldChangesIt(t *testing.T) {
	base := func() sealed.Fields {
		return sealed.Fields{Caller: "garam", Name: "k", Hosts: []string{"a.example", "b.example"}, Provider: "oauthRefresh",
			OAuthRefresh: &sealed.OAuthRefresh{TokenURL: "https://idp.example/token", ClientID: "c", ClientAuth: "none"}}
	}
	want := string(infoOf(t, base(), sealed.ValueLabel))
	same := base()
	same.Hosts = []string{"b.example", "a.example"}
	assert.Equal(t, want, string(infoOf(t, same, sealed.ValueLabel)), "control: the hosts' order is not bound")
	for what, change := range map[string]func(*sealed.Fields){
		"caller":    func(f *sealed.Fields) { f.Caller = "other" },
		"name":      func(f *sealed.Fields) { f.Name = "k2" },
		"hosts":     func(f *sealed.Fields) { f.Hosts = f.Hosts[:1] },
		"body":      func(f *sealed.Fields) { f.Body = true },
		"query":     func(f *sealed.Fields) { f.Query = true },
		"provider":  func(f *sealed.Fields) { f.Provider = "" },
		"tokenUrl":  func(f *sealed.Fields) { f.OAuthRefresh.TokenURL = "https://evil.example/token" },
		"clientId":  func(f *sealed.Fields) { f.OAuthRefresh.ClientID = "d" },
		"clientAut": func(f *sealed.Fields) { f.OAuthRefresh.ClientAuth = "client_secret_basic" },
		"scope":     func(f *sealed.Fields) { f.OAuthRefresh.Scope = "all" },
	} {
		f := base()
		change(&f)
		assert.NotEqual(t, want, string(infoOf(t, f, sealed.ValueLabel)), what)
	}
}

func TestInfo_BindsAnLLMSecretsAPIModelsAndLimits(t *testing.T) {
	base := func() sealed.Fields {
		return sealed.Fields{Caller: "garam", Name: "claude", Hosts: []string{"api.anthropic.com"}, Provider: "llm",
			LLM: &sealed.LLM{Provider: "anthropic", AllowedModels: []string{"m-a", "m-b"}, RequestsPerMinute: 60, TokensPerDay: 1000}}
	}
	want := string(infoOf(t, base(), sealed.ValueLabel))
	assert.Contains(t, want, `"llm":{"allowedModels":["m-a","m-b"],"limits":{"requestsPerMinute":60,"tokensPerDay":1000},"provider":"anthropic"}`)
	same := base()
	same.LLM.AllowedModels = []string{"m-b", "m-a"}
	assert.Equal(t, want, string(infoOf(t, same, sealed.ValueLabel)), "control: the models' order is not bound")
	for what, change := range map[string]func(*sealed.Fields){
		"llm provider":      func(f *sealed.Fields) { f.LLM.Provider = "openai" },
		"allowedModels":     func(f *sealed.Fields) { f.LLM.AllowedModels = []string{"m-a"} },
		"requestsPerMinute": func(f *sealed.Fields) { f.LLM.RequestsPerMinute = 0 },
		"tokensPerDay":      func(f *sealed.Fields) { f.LLM.TokensPerDay = 1001 },
	} {
		f := base()
		change(&f)
		assert.NotEqual(t, want, string(infoOf(t, f, sealed.ValueLabel)), what)
	}
	fixed := base()
	fixed.Provider = ""
	assert.NotContains(t, string(infoOf(t, fixed, sealed.ValueLabel)), `"llm"`, "llm is bound only for an llm secret")
}

func TestInfo_RefusesAStringThatIsNotUTF8(t *testing.T) {
	base := func() sealed.Fields {
		return sealed.Fields{Caller: "garam", Name: "k", Hosts: []string{"a.example", "b.example"}, Provider: "oauthRefresh",
			OAuthRefresh: &sealed.OAuthRefresh{TokenURL: "https://idp.example/token", ClientID: "c", ClientAuth: "none"}}
	}
	// Control: U+FFFD itself is well-formed, and is what a range over the ill-formed strings below reads.
	ok := base()
	ok.Hosts[1] = "b\uFFFD.example"
	infoOf(t, ok, sealed.ValueLabel)

	for what, c := range map[string]struct {
		change func(*sealed.Fields)
		field  string
	}{
		"a lone high surrogate's encoding": {func(f *sealed.Fields) { f.Caller = "gar\xed\xa0\x80am" }, "caller"},
		"a lone low surrogate's encoding":  {func(f *sealed.Fields) { f.OAuthRefresh.Scope = "a\xed\xbf\xbf" }, "oauthRefresh.scope"},
		"a byte no UTF-8 sequence holds":   {func(f *sealed.Fields) { f.Hosts[1] = "b\xff.example" }, "hosts[1]"},
		"a sequence cut short":             {func(f *sealed.Fields) { f.Name = "k\xc3" }, "name"},
	} {
		f := base()
		c.change(&f)
		for _, label := range []string{sealed.ValueLabel, sealed.ClientSecretLabel} {
			info, err := f.Info(label)
			require.ErrorIs(t, err, sealed.ErrNotUTF8, what)
			assert.ErrorContains(t, err, c.field, what)
			assert.Nil(t, info, what)
		}
	}
}

func TestInfo_WritesStringsAsRFC8785Does(t *testing.T) {
	f := sealed.Fields{Caller: "c", Name: "n", Hosts: []string{"q\"\\\b\f\n\r\t\x01\x1f/é <>&"}}
	info := string(infoOf(t, f, ""))
	assert.Contains(t, info, `"hosts":["q\"\\\b\f\n\r\t\u0001\u001f/é`+" "+`<>&"]`,
		"the short escapes, \\u00xx in lowercase for the other controls, and the rest as it is")

	// For ASCII with no <, > or &, which encoding/json escapes and RFC 8785 does not, the two agree.
	plain := sealed.Fields{Caller: "garam", Name: "k", Hosts: []string{"a.example"}, Body: true, Provider: "githubApp",
		GitHubApp: &sealed.GitHubApp{AppID: 12, InstallationID: 34, API: "https://x.example/api"}}
	js, err := json.Marshal(map[string]any{"body": true, "caller": "garam", "hosts": []string{"a.example"}, "name": "k", "provider": "githubApp", "query": false,
		"githubApp": map[string]any{"appId": 12, "installationId": 34, "api": "https://x.example/api"}})
	require.NoError(t, err)
	assert.Equal(t, "\x00"+string(js), string(infoOf(t, plain, "")))
}

// infoOf returns f's info under label, failing t where f has none.
func infoOf(t *testing.T, f sealed.Fields, label string) []byte {
	t.Helper()
	info, err := f.Info(label)
	require.NoError(t, err)
	return info
}
