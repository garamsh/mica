package command

import (
	"crypto/x509"
	"fmt"
	"io"
	"time"

	"github.com/garamsh/mvmd/lib/identity"
)

// personNotice is where a command that opens a person file warns that the file is due to renew:
// the stderr Run was given. Run sets it, so the package's tests do not run in parallel.
var personNotice io.Writer = io.Discard

// warnRenewal tells w when cert, the certificate of the person file at path, is in its last
// identity.PersonRenewWindow at now, or has ended.
func warnRenewal(w io.Writer, path string, cert *x509.Certificate, now time.Time) {
	switch {
	case !now.Before(cert.NotAfter):
		_, _ = fmt.Fprintf(w, "mvmctl: warning: the certificate of %s ended %s\n", path, cert.NotAfter.Format(time.RFC3339))
	case !now.Before(cert.NotAfter.Add(-identity.PersonRenewWindow)):
		_, _ = fmt.Fprintf(w, "mvmctl: warning: the certificate of %s ends %s\n", path, cert.NotAfter.Format(time.RFC3339))
	}
}
