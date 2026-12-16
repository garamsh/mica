// Command mvm-egress is the egress gateway: it carries the CONNECT tunnels of the workspaces
// mvm-hostd gives it, by their source addresses, or a PC's desktop bots, by their own unix sockets,
// to the destination hosts each may reach, and serves its control API on a unix socket
// (docs/architecture/naru/egress.md).
package main

import (
	"context"
	"crypto/ecdh"
	"errors"
	"flag"
	"fmt"
	"log/slog"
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
	createKey := flag.Bool("create-key", false, "make an X25519 key in the --keys directory, PKCS#8 PEM, mode 0600, when it holds none, as a gateway run on its own on a PC needs")
	flag.Parse()
	log := slog.Default()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *createKey {
		id, err := keys.Create(*keyDir)
		if err != nil {
			return fmt.Errorf("make a key: %w", err)
		}
		if id != "" {
			log.Info("made a key", "dir", *keyDir, "id", id)
		}
	}
	l, err := gateway.ListenUnix(*control)
	if err != nil {
		return err
	}
	held, refused := keys.Load(*keyDir)
	for _, err := range refused {
		log.Error("egress refused a key", "err", err)
	}
	log.Info("keys", "dir", *keyDir, "ids", keys.IDs(held))
	g := gateway.New(gateway.Config{Log: log, Authorities: ca.NewStore(*state), ControlSocket: *control,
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
