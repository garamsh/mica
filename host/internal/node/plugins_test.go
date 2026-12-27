package node

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func devicesOf(from, to int) string {
	var all []string
	for n := from; n < to; n++ {
		all = append(all, fmt.Sprintf(`"d%d/v1":{}`, n))
	}
	return strings.Join(all, ",")
}

func TestParsePlugins(t *testing.T) {
	_, err := parsePlugins(`[{"name":"x","ref":"r","devices":{` + devicesOf(0, 16) + `}}]`)
	require.NoError(t, err)
	tooMany := make([]string, maxPlugins+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf(`{"name":"p%d","ref":"r@%s"}`, i, testDigest)
	}
	for _, tc := range []struct {
		name, value, err string
		want             []wantedPlugin
	}{
		{name: "an empty list", value: `[]`, want: []wantedPlugin{}},
		{
			name:  "a pinned ref with a tag, enabled by default",
			value: `[{"name":"node","ref":"ghcr.io/garamsh/plugins/node:22-ubuntu@` + testDigest + `","options":{"version":"22"}}]`,
			want:  []wantedPlugin{{Name: "node", Ref: "ghcr.io/garamsh/plugins/node:22-ubuntu@" + testDigest, Enabled: true, Repository: "ghcr.io/garamsh/plugins/node", Pinned: true}},
		},
		{
			name:  "a port, no tag, turned off",
			value: `[{"name":"go","ref":"localhost:5000/go@` + testDigest + `","enabled":false}]`,
			want:  []wantedPlugin{{Name: "go", Ref: "localhost:5000/go@" + testDigest, Repository: "localhost:5000/go", Pinned: true}},
		},
		{
			name:  "a tag alone is kept unpinned",
			value: `[{"name":"go","ref":"ghcr.io/garamsh/plugins/go:1.26"}]`,
			want:  []wantedPlugin{{Name: "go", Ref: "ghcr.io/garamsh/plugins/go:1.26", Enabled: true}},
		},
		{
			name:  "devices with settings and without",
			value: `[{"name":"x","ref":"r","devices":{"pointer/v1alpha1":{"speed":3},"keyboard/v1alpha1":{}}}]`,
			want:  []wantedPlugin{{Name: "x", Ref: "r", Enabled: true, Devices: map[string]string{"pointer/v1alpha1": `{"speed":3}`, "keyboard/v1alpha1": `{}`}}},
		},
		{name: "a device with no settings object", value: `[{"name":"x","ref":"r","devices":{"pointer/v1alpha1":true}}]`, err: `the settings of the device "pointer/v1alpha1" are not a JSON object`},
		{name: "a device that is null", value: `[{"name":"x","ref":"r","devices":{"pointer/v1alpha1":null}}]`, err: "are not a JSON object"},
		{name: "more devices than a computer has", value: `[{"name":"x","ref":"r","devices":{` + devicesOf(0, 9) + `}},{"name":"y","ref":"r","devices":{` + devicesOf(9, 17) + `}}]`, err: "more than 16 devices"},
		{name: "not an array", value: `{"name":"go"}`, err: "not a JSON array"},
		{name: "an unknown field", value: `[{"name":"go","ref":"r","version":"1"}]`, err: "not a JSON array"},
		{name: "two values", value: `[] []`, err: "more than one"},
		{name: "a name given twice", value: `[{"name":"go","ref":"a"},{"name":"go","ref":"b"}]`, err: "given twice"},
		{name: "a name the Guest Agent refuses", value: `[{"name":"go lang","ref":"a"}]`, err: "is not 1 to 63"},
		{name: "no ref", value: `[{"name":"go"}]`, err: "no ref"},
		{name: "over the Guest Agent's 32", value: "[" + strings.Join(tooMany, ",") + "]", err: "33 plugins, over 32"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePlugins(tc.value)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			for i := range got {
				if got[i].Pinned {
					assert.Equal(t, testDigest, got[i].Digest.String())
				}
				got[i].Digest = tc.want[i].Digest
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestPluginsCondition(t *testing.T) {
	now := time.Now()
	applied := pluginStatus{Name: "node", State: PluginApplied, Reason: "Applied"}
	off := pluginStatus{Name: "go", State: PluginDisabled, Reason: ReasonPluginDisabled}
	pulling := pluginStatus{Name: "rust", State: PluginPulling, Reason: ReasonPluginPulling, Message: "pulling r"}
	failed := pluginStatus{Name: "python", State: PluginFailed, Reason: ReasonPluginUntrusted, Message: "unsigned"}
	for _, tc := range []struct {
		name     string
		statuses []pluginStatus
		status   metav1.ConditionStatus
		reason   string
		message  string
	}{
		{"none wanted", nil, metav1.ConditionTrue, ReasonPluginsApplied, "0 plugins applied"},
		{"applied and off", []pluginStatus{applied, off}, metav1.ConditionTrue, ReasonPluginsApplied, "1 plugins applied"},
		{"the first not applied is pulled", []pluginStatus{applied, pulling, failed}, metav1.ConditionUnknown, ReasonPluginPulling, "rust: pulling r"},
		{"the first not applied failed", []pluginStatus{off, failed, pulling}, metav1.ConditionFalse, ReasonPluginUntrusted, "python: unsigned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := pluginsCondition(tc.statuses, now)
			assert.Equal(t, ConditionPlugins, c.Type)
			assert.Equal(t, tc.status, c.Status)
			assert.Equal(t, tc.reason, c.Reason)
			assert.Equal(t, tc.message, c.Message)
		})
	}
}
