package main

import (
	"testing"
	"time"
)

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

func TestDiskSleeperOptions(t *testing.T) {
	opts, err := diskSleeperOptions(30*time.Minute, "4Gi", "16Mi")
	if err != nil {
		t.Fatalf("diskSleeperOptions: %v", err)
	}
	if opts.After != 30*time.Minute || opts.Reserve != 4<<30 || opts.SleepRequest.Value() != 16<<20 {
		t.Errorf("diskSleeperOptions = %+v; want 30m, 4 GiB and 16 MiB", opts)
	}
	for _, tc := range []struct {
		after            time.Duration
		reserve, request string
	}{
		{-time.Second, "0", "16Mi"},
		{0, "four", "16Mi"},
		{0, "-1Gi", "16Mi"},
		{0, "0", "-16Mi"},
	} {
		if _, err := diskSleeperOptions(tc.after, tc.reserve, tc.request); err == nil {
			t.Errorf("diskSleeperOptions(%s, %q, %q) took them; want an error", tc.after, tc.reserve, tc.request)
		}
	}
}
