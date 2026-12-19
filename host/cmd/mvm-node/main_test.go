package main

import (
	"net/netip"
	"slices"
	"strings"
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

func TestEgressOptions(t *testing.T) {
	opts, err := egressOptions("/run/sluice/control.sock", "10.77.0.1", "192.168.0.0/16, 10.0.0.5/8", "sluice")
	if err != nil {
		t.Fatalf("egressOptions: %v", err)
	}
	want := []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("10.0.0.0/8")}
	if opts.Listen != netip.MustParseAddr("10.77.0.1") || !slices.Equal(opts.Forbidden, want) || opts.SecretNamespace != "sluice" {
		t.Errorf("egressOptions = %+v; want 10.77.0.1, %v and the namespace sluice", opts, want)
	}
	if opts, err := egressOptions("", "", "not a prefix", "Not A Namespace"); err != nil || opts.Listen.IsValid() {
		t.Errorf("egressOptions with no control socket = %+v, %v; want nothing read", opts, err)
	}
	for _, tc := range []struct{ control, listen, forbidden, namespace string }{
		{"sluice.sock", "10.77.0.1", "", ""},
		{"/run/sluice/control.sock", "", "", ""},
		{"/run/sluice/control.sock", "fd77::1", "", ""},
		{"/run/sluice/control.sock", "10.77.0.1", "192.168.0.0", ""},
		{"/run/sluice/control.sock", "10.77.0.1", "", "Not_A_Namespace"},
	} {
		if _, err := egressOptions(tc.control, tc.listen, tc.forbidden, tc.namespace); err == nil {
			t.Errorf("egressOptions(%q, %q, %q, %q) took them; want an error", tc.control, tc.listen, tc.forbidden, tc.namespace)
		}
	}
}

func TestTemplateDiskBudget(t *testing.T) {
	if budget, err := templateDiskBudget("40Gi"); err != nil || budget != 40<<30 {
		t.Fatalf("40Gi: %d, %v", budget, err)
	}
	if budget, err := templateDiskBudget("0"); err != nil || budget != 0 {
		t.Fatalf("0, no budget: %d, %v", budget, err)
	}
	for _, bad := range []string{"-1Gi", "lots"} {
		if _, err := templateDiskBudget(bad); err == nil || !strings.Contains(err.Error(), "--template-disk-budget") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
