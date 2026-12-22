package command_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHostCheck_PrintsEveryConditionOfTheHostItRunsOn runs on whatever host runs the test, so it
// asserts the shape of the answer and not which conditions the host meets.
func TestHostCheck_PrintsEveryConditionOfTheHostItRunsOn(t *testing.T) {
	out, err := run(t, "host", "check", "--state-dir", t.TempDir())

	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.GreaterOrEqual(t, len(lines), 14, out)
	missing := 0
	for _, l := range lines[:14] {
		switch {
		case strings.HasPrefix(l, "ok "):
		case strings.HasPrefix(l, "missing "):
			missing++
		case strings.HasPrefix(l, "warning "):
		default:
			t.Errorf("%q is none of ok, warning and missing", l)
		}
	}
	if missing == 0 {
		assert.NoError(t, err)
		return
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the host misses")
}

func TestHostCheck_TakesNoArgument(t *testing.T) {
	_, err := run(t, "host", "check", "--state-dir", t.TempDir(), "extra")
	require.ErrorContains(t, err, "0 argument(s) expected, got 1")

	_, err = run(t, "host", "check", "--state-dir", t.TempDir())
	if err != nil {
		assert.NotContains(t, err.Error(), "argument", "without the argument the check itself answers")
	}
}

func TestHostImageCache_TakesNoArgument(t *testing.T) {
	_, err := run(t, "host", "image-cache", "extra")
	require.ErrorContains(t, err, "0 argument(s) expected, got 1")
}

func TestHostCheck_UnderDigestAtPullWarnsOfTheImageCacheAndCountsItMet(t *testing.T) {
	out, err := run(t, "host", "check", "--state-dir", t.TempDir(), "--image-integrity", "digest-at-pull")

	assert.Contains(t, out, "warning  micad's image cache")
	assert.Contains(t, out, "ADR 0171 item 4")
	if err != nil {
		assert.NotContains(t, err.Error(), "image cache", "a warning is not a missing condition")
	}
}

func TestHostCheck_RefusesAnIntegrityItDoesNotKnow(t *testing.T) {
	_, err := run(t, "host", "check", "--state-dir", t.TempDir(), "--image-integrity", "off")
	require.ErrorContains(t, err, `--image-integrity "off" is not one of`)
}
