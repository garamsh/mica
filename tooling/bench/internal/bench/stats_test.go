package bench

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPercentile(t *testing.T) {
	ten := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	for _, tc := range []struct {
		name    string
		samples []float64
		p       int
		want    float64
	}{
		{"no samples", nil, 50, 0},
		{"one sample", []float64{7}, 50, 7},
		{"one sample p95", []float64{7}, 95, 7},
		{"median of ten", ten, 50, 5},
		{"p95 of ten", ten, 95, 10},
		{"unsorted input", []float64{3, 1, 2}, 50, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, Percentile(tc.samples, tc.p))
		})
	}
}

func TestPercentileLeavesSamplesUnsorted(t *testing.T) {
	samples := []float64{3, 1, 2}
	Percentile(samples, 50)
	require.Equal(t, []float64{3, 1, 2}, samples)
}
