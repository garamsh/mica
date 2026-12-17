package nodeapi

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// PropertyPort is the action property a port call is authorized with: the
// guest port it acts on, in decimal (ADR 0125 item 6).
const PropertyPort = "port"

// ParsePort answers s as a guest port: a decimal number from 1 to 65535,
// written without a sign or a leading zero.
func ParsePort(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != s {
		return 0, fmt.Errorf("port %q is not a number from 1 to 65535", s)
	}
	return n, nil
}

// ExposedPort is a guest port the node passes requests to, and its preview
// URL; URL is empty while the node has no URL template.
type ExposedPort struct {
	Port int    `json:"port"`
	URL  string `json:"url,omitempty"`
}

// PortList answers a port listing: the Sandbox's exposed ports, lowest first.
type PortList struct {
	Ports []ExposedPort `json:"ports"`
}

// The placeholders a URL template may hold.
const (
	// PlaceholderPort is the exposed guest port, in decimal.
	PlaceholderPort = "{port}"
	// PlaceholderSandbox is the Sandbox's uid without its hyphens, 32
	// lowercase hexadecimal digits.
	PlaceholderSandbox = "{sandbox}"
)

// URLTemplate makes a port's preview URL, such as
// "https://{port}-{sandbox}.preview.example.com/" (garamsh/garam#3010). The
// zero value makes no URL.
type URLTemplate struct {
	raw string
}

// ParseURLTemplate answers s as a URL template, refusing one that holds a
// placeholder other than {port} and {sandbox}, a brace outside them, or that
// is not an absolute http or https URL once they are filled. Empty answers
// the zero template.
func ParseURLTemplate(s string) (URLTemplate, error) {
	if s == "" {
		return URLTemplate{}, nil
	}
	rest := s
	for {
		open := strings.IndexAny(rest, "{}")
		if open < 0 {
			break
		}
		if rest[open] == '}' {
			return URLTemplate{}, fmt.Errorf("URL template %q has a } that closes no placeholder", s)
		}
		end := strings.IndexByte(rest[open:], '}')
		if end < 0 {
			return URLTemplate{}, fmt.Errorf("URL template %q has a { that is not closed", s)
		}
		name := rest[open : open+end+1]
		if name != PlaceholderPort && name != PlaceholderSandbox {
			return URLTemplate{}, fmt.Errorf("URL template %q holds %s; only %s and %s are known", s, name, PlaceholderPort, PlaceholderSandbox)
		}
		rest = rest[open+end+1:]
	}
	t := URLTemplate{raw: s}
	u, err := url.Parse(t.URL(65535, "00000000-0000-0000-0000-000000000000"))
	if err != nil {
		return URLTemplate{}, fmt.Errorf("URL template %q does not make a URL: %w", s, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return URLTemplate{}, fmt.Errorf("URL template %q does not make an absolute http or https URL", s)
	}
	return t, nil
}

// IsZero answers whether the template makes no URL.
func (t URLTemplate) IsZero() bool { return t.raw == "" }

// String answers the template as it was given.
func (t URLTemplate) String() string { return t.raw }

// URL answers the preview URL of port on the Sandbox of sandboxUID, or empty
// for the zero template or an empty uid.
func (t URLTemplate) URL(port int, sandboxUID string) string {
	if t.raw == "" || sandboxUID == "" {
		return ""
	}
	return strings.NewReplacer(
		PlaceholderPort, strconv.Itoa(port),
		PlaceholderSandbox, strings.ToLower(strings.ReplaceAll(sandboxUID, "-", "")),
	).Replace(t.raw)
}
