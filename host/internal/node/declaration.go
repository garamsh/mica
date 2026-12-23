package node

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/workspaceapi"
	"github.com/garamsh/mica/lib/workspaceapi/suspendpin"
)

// declaration is what a Pod declared that its VM and programs were made from
// (suspendpin.Declaration).
type declaration = suspendpin.Declaration

// declarationOf answers what spec declares.
func declarationOf(spec corev1.PodSpec) (*declaration, error) { return suspendpin.Of(spec) }

// declarationMismatch answers why a snapshot of a VM of a Pod that declared
// held is not restored into a Pod that declares now, or an empty string. A nil
// declaration matches: a record written before holds none.
func declarationMismatch(held, now *declaration) string {
	if held == nil || now == nil {
		return ""
	}
	why := limitsMismatch(held.Limits, now.Limits)
	for _, name := range slices.Sorted(maps.Keys(held.Containers)) {
		if digest, ok := now.Containers[name]; ok && digest != held.Containers[name] {
			why = append(why, "container "+name+": its command, arguments, working directory, environment, security context, volume mounts or restart policy changed")
		}
	}
	if held.Pod != now.Pod {
		why = append(why, "the Pod: its security context, process namespace sharing or volumes changed")
	}
	return strings.Join(why, "; ")
}

// limitsMismatch names each limit of held that now does not have, with both
// sizes, and the containers where they are not the same ones.
func limitsMismatch(held, now workspaceapi.PodLimits) []string {
	was, is := slices.Sorted(maps.Keys(held.Containers)), slices.Sorted(maps.Keys(now.Containers))
	if !slices.Equal(was, is) {
		return []string{fmt.Sprintf("it was taken with the containers [%s], and the Pod has [%s]", strings.Join(was, ", "), strings.Join(is, ", "))}
	}
	var why []string
	compare := func(of string, held, now workspaceapi.Limits) {
		for _, f := range []struct{ name, was, is string }{{"cpu", held.CPU, now.CPU}, {"memory", held.Memory, now.Memory}} {
			if !sameQuantity(f.was, f.is) {
				why = append(why, fmt.Sprintf("%s: %s %s, now %s", of, f.name, cmp.Or(f.was, "unlimited"), cmp.Or(f.is, "unlimited")))
			}
		}
	}
	compare("the Pod", held.Pod, now.Pod)
	for _, name := range is {
		compare("container "+name, held.Containers[name], now.Containers[name])
	}
	return why
}

// sameQuantity answers whether two quantities are one size, however written.
func sameQuantity(a, b string) bool {
	if a == b {
		return true
	}
	x, errX := resource.ParseQuantity(a)
	y, errY := resource.ParseQuantity(b)
	return errX == nil && errY == nil && x.Cmp(y) == 0
}

// declarationFor answers what the Pod a Sandbox runs as declared when its VM
// was made, or nil.
func (s *Shim) declarationFor(sandbox nodeapi.Sandbox) *declaration {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.recs.byPod(sandbox.Namespace, sandbox.Name)
	if c == nil {
		return nil
	}
	return c.Declared
}
