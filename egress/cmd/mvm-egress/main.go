// Command mvm-egress is the egress gateway: it carries the CONNECT tunnels of the workspaces
// mvm-hostd gives it, by their source addresses, to the destination hosts each may reach, and
// serves its control API on a unix socket (docs/architecture/naru/egress.md).
package main

import (
	"context"
	"crypto/ecdh"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/garamsh/mvmd/egress/internal/ca"
	"github.com/garamsh/mvmd/egress/internal/gateway"
	"github.com/garamsh/mvmd/egress/internal/keys"
	"github.com/garamsh/mvmd/lib/wire"
)

func main() {
	if err := run(); err != nil {
		slog.Error("mvm-egress", "err", err)
		os.Exit(1)
	}
}

func run() error {
	control := flag.String("control", wire.EgressControlSocket, "the unix socket the control API is served on")
	state := flag.String("state", gateway.DefaultStateDir, "the directory, mode 0700, that keeps each workspace's CA")
	keyDir := flag.String("keys", gateway.DefaultKeyDir, "the directory of the private keys secrets are sealed to, one PKCS#8 PEM file each, mode 0600")
	flag.Parse()
	log := slog.Default()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	l, err := listenUnix(*control)
	if err != nil {
		return err
	}
	held, refused := keys.Load(*keyDir)
	for _, err := range refused {
		log.Error("egress refused a key", "err", err)
	}
	log.Info("keys", "dir", *keyDir, "ids", keys.IDs(held))
	g := gateway.New(gateway.Config{Log: log, Authorities: ca.NewStore(*state),
		Keys: func() (map[string]*ecdh.PrivateKey, []error) { return keys.Load(*keyDir) }})
	srv := &http.Server{Handler: g.ControlHandler(), ReadHeaderTimeout: 5 * time.Second}
	errs := make(chan error, 1)
	go func() { errs <- srv.Serve(l) }()
	log.Info("serving", "control", *control)
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return errors.Join(err, srv.Shutdown(sctx), g.Close())
}

// listenUnix listens on the unix socket at path, mode 0600, after removing a socket a previous
// run left there. It refuses to remove anything at path that is not a socket.
func listenUnix(path string) (net.Listener, error) {
	switch fi, err := os.Lstat(path); {
	case err == nil && fi.Mode().Type() != fs.ModeSocket:
		return nil, fmt.Errorf("%s exists and is not a socket", path)
	case err == nil:
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	// The umask makes the socket 0600 as it is created, with no moment at a looser mode.
	old := syscall.Umask(0o177)
	defer syscall.Umask(old)
	return net.Listen("unix", path)
}
