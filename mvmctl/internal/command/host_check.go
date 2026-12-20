package command

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/pflag"

	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck"
	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck/linux"
)

// hostCheck is host check: the conditions of naru ADR 0143 and ADR 0087 read from the host it runs
// on, one line each, and an error naming every unmet one. A condition met with a warning (ADR 0171
// item 6) is a line of its own and no error.
func hostCheck(fs *pflag.FlagSet) runner {
	stateDir := fs.String("state-dir", hostcheck.DefaultStateDir, "mvmd's state directory, the state_dir of its configuration; the check makes and removes a file in its image cache, images under it, or in the nearest directory of that path that exists")
	integrity := fs.String("image-integrity", string(hostcheck.FSVerity), fmt.Sprintf("the image_store.integrity of mvmd's configuration, %q or %q; under %q the image cache is met with a warning of what that mode does not check (ADR 0171)", hostcheck.FSVerity, hostcheck.DigestAtPull, hostcheck.DigestAtPull))
	return func(args []string, stdout, _ io.Writer) error {
		if err := positional(args, 0); err != nil {
			return err
		}
		mode := hostcheck.Integrity(*integrity)
		if !mode.Valid() {
			return fmt.Errorf("--image-integrity %q is not one of %q and %q", *integrity, hostcheck.FSVerity, hostcheck.DigestAtPull)
		}
		var missing []string
		for _, r := range hostcheck.Check(os.DirFS("/"), linux.Kernel{}, *stateDir, mode) {
			if r.Met() && r.Warning != "" {
				_, _ = fmt.Fprintf(stdout, "warning  %s: %s\n", r.Condition, r.Warning)
				continue
			}
			if r.Met() {
				_, _ = fmt.Fprintf(stdout, "ok       %s\n", r.Condition)
				continue
			}
			_, _ = fmt.Fprintf(stdout, "missing  %s: %s\n", r.Condition, r.Missing)
			missing = append(missing, r.Condition)
		}
		if len(missing) > 0 {
			return fmt.Errorf("the host misses %d condition(s) naru runs under (naru ADR 0143, ADR 0087): %s", len(missing), strings.Join(missing, "; "))
		}
		return nil
	}
}
