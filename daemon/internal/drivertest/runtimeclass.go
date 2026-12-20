package drivertest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// RuntimeClassOverhead answers the memory in bytes and the CPUs of the
// overhead.podFixed of the RuntimeClass name in
// packaging/kubernetes/runtimeclasses.yaml, which the chart's test holds its
// RuntimeClasses equal to. A Driver's test holds the overhead its VMM's cgroup
// is given within it, since that cgroup is below the Pod's, which the kubelet
// sizes by the Pod's limits and this overhead (ADR 0192).
func RuntimeClassOverhead(t *testing.T, name string) (memoryBytes uint64, cpus float64) {
	t.Helper()
	_, here, _, ok := runtime.Caller(0)
	require.True(t, ok)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(here), "..", "..", "..", "packaging", "kubernetes", "runtimeclasses.yaml"))
	require.NoError(t, err)
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var rc struct {
			Metadata struct{ Name string }
			Overhead struct {
				PodFixed struct{ CPU, Memory string } `yaml:"podFixed"`
			}
		}
		err := dec.Decode(&rc)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if rc.Metadata.Name != name {
			continue
		}
		memoryBytes, err = parseBytes(rc.Overhead.PodFixed.Memory)
		require.NoError(t, err, "RuntimeClass %s", name)
		cpus, err = parseCPUs(rc.Overhead.PodFixed.CPU)
		require.NoError(t, err, "RuntimeClass %s", name)
		return memoryBytes, cpus
	}
	t.Fatalf("packaging/kubernetes/runtimeclasses.yaml has no RuntimeClass %s", name)
	return 0, 0
}

// parseBytes reads a Kubernetes memory quantity of a binary suffix or none.
func parseBytes(q string) (uint64, error) {
	for suffix, unit := range map[string]uint64{"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30} {
		if n, ok := strings.CutSuffix(q, suffix); ok {
			v, err := strconv.ParseUint(n, 10, 64)
			return v * unit, err
		}
	}
	v, err := strconv.ParseUint(q, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("memory %q is not a quantity of Ki, Mi, Gi or bytes", q)
	}
	return v, nil
}

// parseCPUs reads a Kubernetes CPU quantity in millicores or whole CPUs.
func parseCPUs(q string) (float64, error) {
	if n, ok := strings.CutSuffix(q, "m"); ok {
		v, err := strconv.ParseUint(n, 10, 64)
		return float64(v) / 1000, err
	}
	v, err := strconv.ParseFloat(q, 64)
	if err != nil {
		return 0, fmt.Errorf("cpu %q is not a quantity of millicores or CPUs", q)
	}
	return v, nil
}
