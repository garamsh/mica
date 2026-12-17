package nodeapi_test

import (
	"testing"

	"github.com/garamsh/mvmd/lib/nodeapi"
)

func TestParsePort(t *testing.T) {
	for in, want := range map[string]int{"1": 1, "8080": 8080, "65535": 65535} {
		got, err := nodeapi.ParsePort(in)
		if err != nil || got != want {
			t.Errorf("ParsePort(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "0", "65536", "-1", "+80", "080", "8o", " 80"} {
		if _, err := nodeapi.ParsePort(bad); err == nil {
			t.Errorf("ParsePort(%q) accepted", bad)
		}
	}
}

func TestURLTemplate(t *testing.T) {
	tmpl, err := nodeapi.ParseURLTemplate("https://{port}-{sandbox}.preview.garam.example/")
	if err != nil {
		t.Fatalf("control: the agreed template is refused: %v", err)
	}
	got := tmpl.URL(5173, "8F14E45F-CEEA-467A-9575-0C2A2C1D7B10")
	if want := "https://5173-8f14e45fceea467a95750c2a2c1d7b10.preview.garam.example/"; got != want {
		t.Errorf("URL = %q, want %q", got, want)
	}
	if got := tmpl.URL(80, ""); got != "" {
		t.Errorf("a Sandbox without a uid has URL %q", got)
	}

	zero, err := nodeapi.ParseURLTemplate("")
	if err != nil || !zero.IsZero() || zero.URL(80, "u") != "" {
		t.Errorf("the empty template is %v, %v; want the zero template, which makes no URL", zero, err)
	}

	for _, bad := range []string{
		"https://{port}-{uid}.preview.example/",
		"https://{port-{sandbox}.preview.example/",
		"https://port}-{sandbox}.preview.example/",
		"https://{Port}.preview.example/",
		"ftp://{port}-{sandbox}.preview.example/",
		"/{port}/{sandbox}/",
		"https://{port} {sandbox}.preview.example/",
	} {
		if _, err := nodeapi.ParseURLTemplate(bad); err == nil {
			t.Errorf("ParseURLTemplate(%q) accepted", bad)
		}
	}
}
