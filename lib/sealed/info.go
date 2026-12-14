package sealed

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The labels that begin an info, one for each kind of value sealed, so that a sealed value of one
// kind does not open as the other.
const (
	// ValueLabel begins the info of a secret's value.
	ValueLabel = "mvmd egress secret value v1"
	// ClientSecretLabel begins the info of an oauthRefresh secret's client secret.
	ClientSecretLabel = "mvmd egress oauth client secret v1"
)

// MaxJSONInteger is the largest integer RFC 8785 writes exactly: an integer above it is written
// as the nearest IEEE 754 double, which another encoder may round differently.
const MaxJSONInteger = 1<<53 - 1

// Fields are the fields of a secret that a seal binds: every one but the value (ADR 0104 item 5).
// Provider is the provider as the secret states it, "" for fixed; GitHubApp, OAuthRefresh and LLM
// are bound only for the provider that takes them.
type Fields struct {
	Caller       string
	Name         string
	Hosts        []string
	Body         bool
	Query        bool
	Provider     string
	GitHubApp    *GitHubApp
	OAuthRefresh *OAuthRefresh
	LLM          *LLM
}

// GitHubApp is a githubApp secret's App, as the seal binds it.
type GitHubApp struct {
	AppID          int64
	InstallationID int64
	API            string
}

// OAuthRefresh is an oauthRefresh secret's token endpoint and client, without its client secret,
// as the seal binds them.
type OAuthRefresh struct {
	TokenURL   string
	ClientID   string
	ClientAuth string
	Scope      string
}

// LLM is an llm secret's model API, allowed models and limits, as the seal binds them.
type LLM struct {
	Provider          string
	AllowedModels     []string
	RequestsPerMinute int64
	TokensPerDay      int64
}

// Info is the HPKE info of a value sealed under label for the secret f: the label, a zero byte,
// and the RFC 8785 encoding of the object
//
//	{"body", "caller", "githubApp", "hosts", "llm", "name", "oauthRefresh", "provider", "query"}
//
// whose hosts are sorted, whose provider is "fixed" when f states none, whose githubApp
// ({"api", "appId", "installationId"}) is present only for a githubApp secret, whose
// oauthRefresh ({"clientAuth", "clientId", "scope", "tokenUrl"}) only for an oauthRefresh one,
// and whose llm ({"allowedModels", "limits": {"requestsPerMinute", "tokensPerDay"}, "provider"},
// the models sorted and a limit of 0 written as 0) only for an llm one; an api or a scope that is
// empty is absent. A field that is not well-formed UTF-8, a lone
// surrogate's encoding among them, is refused with ErrNotUTF8 naming it: RFC 8785 has no form for
// it, and writing it as U+FFFD would give two secrets one info.
func (f Fields) Info(label string) ([]byte, error) {
	provider := f.Provider
	if provider == "" {
		provider = "fixed"
	}
	o := object{
		"body":     f.Body,
		"caller":   f.Caller,
		"hosts":    slices.Sorted(slices.Values(f.Hosts)),
		"name":     f.Name,
		"provider": provider,
		"query":    f.Query,
	}
	if provider == "githubApp" && f.GitHubApp != nil {
		a := object{"appId": f.GitHubApp.AppID, "installationId": f.GitHubApp.InstallationID}
		if f.GitHubApp.API != "" {
			a["api"] = f.GitHubApp.API
		}
		o["githubApp"] = a
	}
	if provider == "oauthRefresh" && f.OAuthRefresh != nil {
		r := object{"clientAuth": f.OAuthRefresh.ClientAuth, "clientId": f.OAuthRefresh.ClientID, "tokenUrl": f.OAuthRefresh.TokenURL}
		if f.OAuthRefresh.Scope != "" {
			r["scope"] = f.OAuthRefresh.Scope
		}
		o["oauthRefresh"] = r
	}
	if provider == "llm" && f.LLM != nil {
		o["llm"] = object{
			"allowedModels": slices.Sorted(slices.Values(f.LLM.AllowedModels)),
			"limits":        object{"requestsPerMinute": f.LLM.RequestsPerMinute, "tokensPerDay": f.LLM.TokensPerDay},
			"provider":      f.LLM.Provider,
		}
	}
	var b strings.Builder
	b.WriteString(label)
	b.WriteByte(0)
	if err := canonical(&b, o, ""); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

// ErrNotUTF8 is the error of Info for a field that is not well-formed UTF-8.
var ErrNotUTF8 = errors.New("is not well-formed UTF-8")

// object is a JSON object whose members are strings, booleans, integers, lists of strings and
// objects.
type object map[string]any

// canonical writes v as RFC 8785 writes it. The keys it is given are ASCII, so their order by UTF-16
// code units, which RFC 8785 asks, is their order by bytes. An integer is at most MaxJSONInteger,
// which the callers check, and is written in decimal as ECMAScript writes it. A string that is not
// well-formed UTF-8 is refused, named by its path in v.
func canonical(b *strings.Builder, v any, path string) error {
	switch v := v.(type) {
	case object:
		b.WriteByte('{')
		for i, k := range slices.Sorted(maps.Keys(v)) {
			if i > 0 {
				b.WriteByte(',')
			}
			quote(b, k)
			b.WriteByte(':')
			if err := canonical(b, v[k], strings.TrimPrefix(path+"."+k, ".")); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case []string:
		b.WriteByte('[')
		for i, s := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			if !utf8.ValidString(s) {
				return fmt.Errorf("%s[%d] %w", path, i, ErrNotUTF8)
			}
			quote(b, s)
		}
		b.WriteByte(']')
	case string:
		if !utf8.ValidString(v) {
			return fmt.Errorf("%s %w", path, ErrNotUTF8)
		}
		quote(b, v)
	case bool:
		b.WriteString(strconv.FormatBool(v))
	case int64:
		b.WriteString(strconv.FormatInt(v, 10))
	default:
		panic(fmt.Sprintf("sealed: no canonical form for %T", v))
	}
	return nil
}

// quote writes s as a JSON string as RFC 8785 §3.2.2.2 has it: a quote, a reverse solidus and the
// control characters escaped, with the short forms where JSON has one and \u00xx in lowercase
// hexadecimal otherwise, and every other character as it is. s is well-formed UTF-8, which
// canonical checks.
func quote(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				fmt.Fprintf(b, `\u%04x`, c)
				continue
			}
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
}
