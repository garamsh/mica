package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/pflag"

	"github.com/garamsh/mvmd/lib/wire"
	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck"
	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck/linux"
	"github.com/garamsh/mvmd/mvmctl/internal/imagecache"
	"github.com/garamsh/mvmd/mvmctl/internal/singlehost"
	"github.com/garamsh/mvmd/mvmctl/internal/system"
)

// ExitError ends mvmctl with Code, having said why already.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string { return e.Err.Error() }
func (e *ExitError) Unwrap() error { return e.Err }

// setupSingleHost is setup single-host: the host it runs on set up as a single host, and a caller
// given its certificate, in one run that is safe to repeat (ADR 0089). It writes one line of JSON
// to standard output and its steps to standard error.
func setupSingleHost(fs *pflag.FlagSet) runner {
	caller := fs.String("caller", "garam", "the caller of the Machine API given a certificate, a lowercase DNS label")
	user := fs.String("user", "", "the login the caller's certificate, key and authority are given to")
	gib := fs.Int64("image-cache-gib", 64, "the size in GiB of the image cache's file system, where the host's own takes no fs-verity")
	hostDir := fs.String("host-directory-root", "", "the directory below which a Machine may be given one directory of this host (mvmd ADR 0110); needs the cloud-hypervisor driver and virtiofsd")
	return func(args []string, stdout, stderr io.Writer) error {
		if err := positional(args, 0); err != nil {
			return err
		}
		if err := require(fs, "user"); err != nil {
			return err
		}
		var out singlehost.Outcome
		var err error
		if os.Geteuid() != 0 {
			err = errors.New("setup single-host runs as root")
		} else {
			h := singlehost.Host{
				Root: "/",
				Check: func() []hostcheck.Result {
					return hostcheck.Check(os.DirFS("/"), linux.Kernel{}, hostcheck.DefaultStateDir, hostcheck.FSVerity)
				},
				ImageCache: imagecache.Host{Root: "/", Kernel: linux.Kernel{}, Commands: system.Exec{}},
				Commands:   system.Exec{},
				Signer:     singlehost.SocketSigner{Path: singlehost.SignerSocket},
				Probe:      singlehost.MachineAPIAnswers("/"),
				ProxyProbe: singlehost.ProxyForwards(wire.ProxyHealthAddr),
				Log:        stderr,
				Now:        time.Now,
				Wait:       2 * time.Minute,
				Poll:       time.Second,
			}
			out, err = h.Setup(context.Background(), singlehost.Options{Caller: *caller, User: *user, ImageCacheBytes: *gib << 30, HostDirectoryRoot: *hostDir})
		}
		code := singlehost.Report(stdout, out, err)
		switch {
		case code == 0:
			return nil
		case err != nil:
			return &ExitError{Code: code, Err: err}
		default:
			return &ExitError{Code: code, Err: fmt.Errorf("the host misses %d condition(s) naru runs under: %s", len(out.Missing), out.State)}
		}
	}
}
