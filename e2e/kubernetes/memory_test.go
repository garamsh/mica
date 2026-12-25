//go:build kubernetes_real

package kubernetes_test

import (
	"strings"
	"testing"
)

// A suspend writes the VM's memory within the Pod's memory limit. A guest that has used all of its
// memory, part of it held in a tmpfs, is suspended and resumed in turn in both classes, and keeps
// its VM (issue 1420).
func TestMemory_AFullGuestSuspendsAndResumes(t *testing.T) {
	t.Parallel()
	for _, class := range []string{"mica-light", "mica-computer"} {
		t.Run(class, func(t *testing.T) {
			t.Parallel()
			name := "full-" + strings.TrimPrefix(class, "mica-")
			spec := podSpec(busybox, 1000, "")
			spec["runtimeClassName"] = class
			startSandbox(t, name, spec)
			sh(t, name, "dd if=/dev/urandom of=/memory/fill bs=1M count=100 2>/dev/null; dd if=/dev/urandom of=/workspace/fill bs=1M count=300 2>/dev/null")
			boot, sum, n := bootID(t, name), sh(t, name, "sha256sum /memory/fill /workspace/fill >/workspace/sums; cat /workspace/sums"), count(t, name)
			for range 3 {
				suspend(t, name, nil)
				resume(t, name)
				requireMemory(t, name, boot, n)
				sh(t, name, "echo '"+strings.TrimSpace(sum)+"' | sha256sum -c -s")
			}
			must(t, "kubectl", "delete", "sandbox", name)
		})
	}
}
