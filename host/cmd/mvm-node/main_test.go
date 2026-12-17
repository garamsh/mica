package main

import "testing"

func TestNodeAPIEndpoint(t *testing.T) {
	for _, tc := range []struct {
		given, address, nodeIP, want string
	}{
		{"https://node-1.example:7443", ":7443", "", "https://node-1.example:7443"},
		{"", ":7443", "10.0.0.5", "https://10.0.0.5:7443"},
		{"", "0.0.0.0:8443", "fd00::5", "https://[fd00::5]:8443"},
	} {
		got, err := nodeAPIEndpoint(tc.given, tc.address, tc.nodeIP)
		if err != nil || got != tc.want {
			t.Errorf("nodeAPIEndpoint(%q, %q, %q) = %q, %v; want %q", tc.given, tc.address, tc.nodeIP, got, err, tc.want)
		}
	}
	for _, tc := range []struct{ given, address, nodeIP string }{
		{"http://node-1:7443", ":7443", ""},
		{"https://node-1:7443/v1", ":7443", ""},
		{"", ":7443", ""},
		{"", ":7443", "node-1"},
		{"", "7443", "10.0.0.5"},
	} {
		if got, err := nodeAPIEndpoint(tc.given, tc.address, tc.nodeIP); err == nil {
			t.Errorf("nodeAPIEndpoint(%q, %q, %q) = %q, want an error", tc.given, tc.address, tc.nodeIP, got)
		}
	}
}
