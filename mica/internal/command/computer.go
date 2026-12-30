package command

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/mica/internal/screen"
)

const computerScreenLong = `screen serves a page on this machine that shows a computer's screen and passes on what is done there
with the mouse and the keyboard, over the Computer contract. It prints the page's address and goes on
until it is interrupted. Whoever opens that address uses the computer, so it listens on this machine
alone and its path cannot be guessed. The page needs a browser that decodes H.264 (WebCodecs).

The caller needs the rights of a session: to describe the computer, to take the role --role names, to
watch the monitor, and to control the pointer and the keyboard. Without the last two the page only
shows. The first input of a person takes the devices from the agents, who have them again --still
after the last one.`

const computerScreenExample = `  mica computer screen --token-file token --ca-file ca.crt \
    --url https://node-1.example.com:8443/v1/namespaces/team-a/sandboxes/ws-1`

// computerScreen is mica computer screen.
func computerScreen(fs *pflag.FlagSet) runner {
	url := fs.String("url", "", "the computer's URL: the node API's prefix of its Sandbox")
	socket := fs.String("socket", "", "the Unix socket the computer is served on, where --url is http")
	ca := fs.String("ca-file", "", "the certificates of the authorities the server's is checked against, instead of the system's")
	token := fs.String("token-file", "", "a file with the caller's bearer token, read again at every renewal")
	cert := fs.String("cert-file", "", "the caller's client certificate, with --key-file")
	key := fs.String("key-file", "", "its key")
	listen := fs.String("listen", "127.0.0.1:0", "the address of this machine the page is served on")
	role := fs.String("role", "person", "person, or agent for a program that uses the page")
	still := fs.Duration("still", 10*time.Second, "how long after a person's last input the agents may act again")
	return func(args []string, stdout, stderr io.Writer) error {
		if err := positional(args, 0); err != nil {
			return err
		}
		if err := require(fs, "url"); err != nil {
			return err
		}
		opts := screen.Options{Endpoint: wire.Endpoint{URL: *url, Socket: *socket}, Still: *still, Token: tokenFile(*token)}
		switch *role {
		case "person":
			opts.Role = computerv1alpha1.Role_ROLE_PERSON
		case "agent":
			opts.Role = computerv1alpha1.Role_ROLE_AGENT
		default:
			return fmt.Errorf("--role %q is not person or agent", *role)
		}
		if *still <= 0 {
			return errors.New("--still is above 0")
		}
		if want := map[bool]string{true: "http://", false: "https://"}[*socket != ""]; !strings.HasPrefix(*url, want) {
			return fmt.Errorf("--url %q does not begin with %s", *url, want)
		}
		var err error
		if opts.Endpoint.TLS, err = clientTLS(*ca, *cert, *key); err != nil {
			return err
		}
		if _, err := opts.Token(); err != nil {
			return err
		}
		lis, err := net.Listen("tcp", *listen)
		if err != nil {
			return fmt.Errorf("--listen: %w", err)
		}
		defer func() { _ = lis.Close() }()
		if a, ok := lis.Addr().(*net.TCPAddr); !ok || !a.IP.IsLoopback() {
			return fmt.Errorf("--listen %s is not an address of this machine alone, and the page is not encrypted", *listen)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		server, page := screen.NewServer(lis, opts)
		_, _ = fmt.Fprintln(stdout, page)
		return serveUntil(ctx, lis, server)
	}
}

// serveUntil serves until ctx ends, and with it every page that is open.
func serveUntil(ctx context.Context, lis net.Listener, h http.Handler) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	stopped := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stopped()
	if err := srv.Serve(lis); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func tokenFile(path string) func() (string, error) {
	return func() (string, error) {
		if path == "" {
			return "", nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("--token-file: %w", err)
		}
		token := strings.TrimSpace(string(b))
		if token == "" {
			return "", fmt.Errorf("--token-file: %s is empty", path)
		}
		return token, nil
	}
}

func clientTLS(ca, cert, key string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if ca != "" {
		b, err := os.ReadFile(ca)
		if err != nil {
			return nil, fmt.Errorf("--ca-file: %w", err)
		}
		if cfg.RootCAs = x509.NewCertPool(); !cfg.RootCAs.AppendCertsFromPEM(b) {
			return nil, fmt.Errorf("--ca-file: %s has no certificate", ca)
		}
	}
	if cert != "" || key != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, fmt.Errorf("--cert-file and --key-file: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return cfg, nil
}
