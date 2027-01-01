package node

import (
	"encoding/json"
	"fmt"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// AnnotationProbes is the Pod annotation that holds the probes of the Pod's
// VM: a JSON array of the runtime API's Probe objects in their protobuf JSON
// form, such as [{"name":"http","httpGet":{"port":8080,"path":"/healthz"},
// "period":"5s"}]. A Pod carries it from its Sandbox's or SandboxTemplate's
// podTemplate, and containerd copies it into the container's spec, where
// the runtime handler's pod_annotations names it (ADR 0170).
const AnnotationProbes = "sandbox.garam.sh/probes"

// probes answers the probes AnnotationProbes holds in the spec, nil when the
// spec has none, and refuses a value that is not a JSON array of Probe
// objects or holds a probe Create Machine would refuse.
func (s *ociSpec) probes() ([]*v1alpha2.Probe, error) {
	return probesOf(s.Annotations)
}

// CheckProbes refuses a value of AnnotationProbes that is not a JSON array of
// Probe objects or holds a probe Create Machine would refuse.
func CheckProbes(value string) error {
	_, err := probesOf(map[string]string{AnnotationProbes: value})
	return err
}

// probesOf answers the probes AnnotationProbes holds in annotations, nil when
// there is none.
func probesOf(annotations map[string]string) ([]*v1alpha2.Probe, error) {
	value, ok := annotations[AnnotationProbes]
	if !ok {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(value), &items); err != nil {
		return nil, fmt.Errorf("annotation %s is not a JSON array: %w", AnnotationProbes, err)
	}
	probes := make([]*v1alpha2.Probe, 0, len(items))
	for i, item := range items {
		p := &v1alpha2.Probe{}
		if err := protojson.Unmarshal(item, p); err != nil {
			return nil, fmt.Errorf("annotation %s: item %d is not a probe: %w", AnnotationProbes, i, err)
		}
		probes = append(probes, p)
	}
	if err := v1alpha2.ValidateProbes(probes); err != nil {
		return nil, fmt.Errorf("annotation %s: %w", AnnotationProbes, err)
	}
	return probes, nil
}
