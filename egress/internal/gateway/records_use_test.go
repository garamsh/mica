package gateway_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/egress/internal/gateway"
	"github.com/garamsh/mvmd/lib/egressapi"
)

// readRecords reads the gateway's records after seq of epoch through its control API.
func readRecords(t *testing.T, g *gateway.Gateway, epoch string, after int64) egressapi.Records {
	t.Helper()
	rec := httptest.NewRecorder()
	g.ControlHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, egressapi.RecordsPath+"?epoch="+epoch+"&after="+itoa(after), nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var r egressapi.Records
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &r))
	return r
}

func forgetRecords(t *testing.T, g *gateway.Gateway, epoch string, through int64) {
	t.Helper()
	rec := httptest.NewRecorder()
	g.ControlHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, egressapi.RecordsPath+"?epoch="+epoch+"&through="+itoa(through), nil))
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestRecordsOfTheGateway_CountEachValuePutInByWorkspaceSecretHostAndMinute(t *testing.T) {
	f, _ := secretFixture(t, []string{"api.github.com"}, secret{Value: value})
	f.setNow(time.Date(2026, 12, 14, 10, 0, 30, 0, time.UTC))
	for range 3 {
		status, _, _ := do(t, f.client(), newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN"))
		require.Equal(t, http.StatusOK, status)
	}
	f.waitLine("egress request")
	assert.Empty(t, readRecords(t, f.gw, "", 0).Records, "a minute that has not ended is not a record")

	f.setNow(time.Date(2026, 12, 14, 10, 1, 5, 0, time.UTC))
	require.Eventually(t, func() bool {
		select {
		case f.tick <- time.Now():
		default:
		}
		return len(readRecords(t, f.gw, "", 0).Records) > 0
	}, 5*time.Second, 10*time.Millisecond)

	got := readRecords(t, f.gw, "", 0)
	require.Len(t, got.Records, 1)
	use := got.Records[0].SecretUse
	require.NotNil(t, use)
	assert.EqualValues(t, 1, got.Records[0].Seq)
	assert.Equal(t, workspaceID, use.Workspace)
	assert.Equal(t, "alice/github", use.Secret.String())
	assert.Equal(t, "api.github.com", use.Host)
	assert.Equal(t, time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), use.Minute)
	assert.EqualValues(t, 3, use.Count)

	raw, _ := json.Marshal(got)
	assert.NotContains(t, string(raw), value, "no record holds the value")
	assert.NotContains(t, string(raw), "GH_TOKEN", "nor the placeholder")
	assert.NotContains(t, f.log.String(), value)
}

func TestRecordsOfTheGateway_NameASealThatDoesNotOpenOnceWithoutItsBytes(t *testing.T) {
	f, _ := sealedFixture(t)
	bad := secret{Value: value, Key: newKey()}.seal(github, "api.github.com")
	require.NoError(t, f.gw.SetTable(withGitHub(bad)))
	require.NoError(t, f.gw.SetTable(withGitHub(bad)), "the same table again")

	got := readRecords(t, f.gw, "", 0)
	require.Len(t, got.Records, 1)
	fail := got.Records[0].SealFailure
	require.NotNil(t, fail)
	assert.Equal(t, workspaceID, fail.Workspace)
	assert.Equal(t, "alice/github", fail.Secret.String())
	assert.Contains(t, fail.Reason, "holds no key")
	raw, _ := json.Marshal(got)
	assert.NotContains(t, string(raw), value)
	assert.NotContains(t, string(raw), string(bad.Sealed))
	assert.NotContains(t, f.log.String(), string(bad.Sealed))
}
