package command

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/pflag"

	"github.com/garamsh/mvmd/lib/layout"
	"github.com/garamsh/mvmd/lib/layout/pki"
	"github.com/garamsh/mvmd/mvmctl/internal/seed"
)

// installSeedMode is the mode of the seed: its user-data carries the enrollment key.
const installSeedMode = 0o600

// hostInstallSeed is host install-seed: it writes the ISO 9660 NoCloud volume a host boots the
// installer with. The enrollment key is read from a file, never taken from a flag, so it is in no
// shell history and no process list.
func hostInstallSeed(fs *pflag.FlagSet) runner {
	orchURL := fs.String("orch-url", "", "orch's https URL, which the host enrolls with")
	orchCA := fs.String("orch-ca-sha256", "", "the hex SHA-256 of the public key of the authority orch's certificate chains to (mvmctl orch ca prints it)")
	keyFile := fs.String("enroll-key", "", "a file holding the enrollment key, which enroll-key create printed")
	name := fs.String("name", "", "the name the host is listed under until it is admitted, a DNS label (default none: its ID)")
	out := fs.String("out", "", "the ISO to write (0600: it carries the enrollment key; a file already there is replaced)")
	return func(args []string, stdout, stderr io.Writer) error {
		if err := require(fs, "orch-url", "orch-ca-sha256", "enroll-key", "out"); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("host install-seed takes no argument")
		}
		secret, err := readText("--enroll-key", *keyFile)
		if err != nil {
			// The error names the path, and a key typed where a file belongs would be echoed with it.
			return errors.New("--enroll-key takes a file that holds the enrollment key, and that file could not be read")
		}
		img, err := seed.Join{OrchURL: *orchURL, CASHA256: *orchCA, EnrollKey: strings.TrimSpace(secret), Name: *name}.ISO()
		if err != nil {
			return err
		}
		if err := pki.WriteFile(*out, img, installSeedMode); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "mvmctl: wrote %s; attach it to the host as a CD or a disk and boot the installer from the naru-host image\n", *out)
		return nil
	}
}

// parseStorage reads one --storage value, <name>=<label, /dev/path or serial:NUMBER>.
func parseStorage(s string) (layout.StorageDisk, error) {
	name, value, ok := strings.Cut(s, "=")
	if !ok {
		return layout.StorageDisk{}, fmt.Errorf("--storage %q is not <name>=<label, /dev/path or serial:NUMBER>", s)
	}
	if serial, ok := strings.CutPrefix(value, "serial:"); ok {
		if serial == "" {
			return layout.StorageDisk{}, fmt.Errorf("--storage %q names no serial number", s)
		}
		return layout.StorageDisk{Name: name, Serial: serial}, nil
	}
	if strings.HasPrefix(value, "/dev/") {
		return layout.StorageDisk{Name: name, Device: value}, nil
	}
	return layout.StorageDisk{Name: name, Label: value}, nil
}

// parseExtension reads one --extension value, <name> or <name>=<SHA-256 of the image>.
func parseExtension(e string) (layout.Extension, error) {
	name, digest, pinned := strings.Cut(e, "=")
	if name == "" || (pinned && digest == "") {
		return layout.Extension{}, fmt.Errorf("--extension %q is not <name> or <name>=<SHA-256 of the image>", e)
	}
	return layout.Extension{Name: name, SHA256: digest}, nil
}
