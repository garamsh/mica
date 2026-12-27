//go:build kubernetes_real

package kubernetes_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A Pod has in mica-light the groups it has under runc, the node's default: in its init container,
// its sidecar, its main container and a command. The same Pod runs on both and id -G is compared.
func TestGroups_AreThoseTheSamePodHasUnderRunc(t *testing.T) {
	for _, c := range []struct {
		name     string
		security object
		has, not []string
	}{
		{
			// Root's group is one a Pod may name, for a user that is not root.
			name:     "named",
			security: object{"runAsUser": 1000, "runAsGroup": 1000, "supplementalGroups": []int{0, 4000}, "fsGroup": 3000},
			has:      []string{"0", "1000", "3000", "4000"},
		},
		{
			// busybox's /etc/group puts root in wheel, 10, which Merge adds to the Pod's groups.
			name:     "merge",
			security: object{"runAsUser": 0, "supplementalGroups": []int{4000}, "supplementalGroupsPolicy": "Merge"},
			has:      []string{"0", "10", "4000"},
		},
		{
			// Strict allows only the groups the Pod names, so the image's is not the process's.
			name:     "strict",
			security: object{"runAsUser": 0, "supplementalGroups": []int{4000}, "supplementalGroupsPolicy": "Strict"},
			has:      []string{"0", "4000"},
			not:      []string{"10"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			underRunc := groupsOf(t, "groups-"+c.name+"-runc", "", c.security)
			for _, group := range c.has {
				require.Contains(t, strings.Fields(underRunc["main"]), group, "the setup: runc gives the group")
			}
			for _, group := range c.not {
				require.NotContains(t, strings.Fields(underRunc["main"]), group, "the setup: runc leaves the group out")
			}
			assert.Equal(t, underRunc, groupsOf(t, "groups-"+c.name+"-mica", "mica-light", c.security))
		})
	}
}

// groupsOf runs a Pod of the runtime class, the node's default for none, and answers what id -G
// printed in each of its containers and in a command of the main one.
func groupsOf(t *testing.T, name, class string, security object) map[string]string {
	t.Helper()
	size := object{"cpu": "250m", "memory": "256Mi"}
	container := func(name, script string) object {
		return object{"name": name, "image": busybox, "command": []string{"sh", "-c", script}, "resources": object{"requests": size, "limits": size}}
	}
	const stay = `id -G; trap 'exit 0' TERM; sleep 3600 & wait $!`
	sidecar := container("sidecar", stay)
	sidecar["restartPolicy"] = "Always"
	spec := object{
		"automountServiceAccountToken": false, "securityContext": security,
		"initContainers": []object{container("init", "id -G"), sidecar},
		"containers":     []object{container("main", stay)},
	}
	if class != "" {
		spec["runtimeClassName"] = class
	}
	startPod(t, name, spec)
	found := map[string]string{"exec": strings.TrimSpace(sh(t, name, "id -G"))}
	for _, c := range []string{"init", "sidecar", "main"} {
		eventually(t, "the output of "+c, func() error {
			out, err := run("", "kubectl", "logs", name, "-c", c)
			found[c] = strings.TrimSpace(out)
			if err == nil && found[c] == "" {
				err = errors.New("nothing printed yet")
			}
			return err
		})
	}
	deletePod(t, name)
	return found
}
