package command

import (
	"bytes"
	"crypto/x509"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/garamsh/mvmd/lib/identity"
)

func TestWarnRenewal_WarnsInTheLastWindowAndOnceTheCertificateHasEnded(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name     string
		notAfter time.Time
		want     string
	}{
		{"before the window", now.Add(identity.PersonRenewWindow + time.Hour), ""},
		{"in the window", now.Add(time.Hour), "mvmctl: warning: the certificate of p.yaml ends 2026-12-19T01:00:00Z\n"},
		{"ended", now.Add(-time.Hour), "mvmctl: warning: the certificate of p.yaml ended 2026-12-18T23:00:00Z\n"},
	} {
		var w bytes.Buffer
		warnRenewal(&w, "p.yaml", &x509.Certificate{NotAfter: c.notAfter}, now)
		assert.Equal(t, c.want, w.String(), c.name)
	}
}
