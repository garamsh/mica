// Command mvm-controller is mvmd's cluster controller: for now its admission webhooks, the
// cluster's Sandbox limit and the refusal of a Pod of an mvmd RuntimeClass that carries a
// probe, a hostPath volume or a secret reference (ADR 0118, #1079), and the check of its images'
// signatures against the cluster's TrustPolicy (ADR 0118 item 15, #1072), and the checks of a
// SandboxSnapshot's references and the pinning of a Pod restored from one to its node (ADR 0169).
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/garamsh/mvmd/controller/internal/app"
)

func main() {
	var (
		maxSandboxes   = flag.Int("max-sandboxes", 0, "the most Sandboxes the cluster holds; a create past it is refused with 429 machine-limit; 0 is no limit")
		runtimeClasses = flag.String("runtime-classes", "mvmd-light,mvmd-computer", "comma-separated RuntimeClasses whose Pods carry no probe, hostPath volume or secret reference, and whose images are checked against the TrustPolicy")
		imageTimeout   = flag.Duration("image-check-timeout", 5*time.Second, "how long one Pod's image check waits on registries; keep it below the image webhooks' timeoutSeconds")
		registryCAFile = flag.String("registry-ca-file", "", "PEM file of certificate authorities trusted for registries beside the system's")
		webhookHost    = flag.String("webhook-host", "", "address the webhook server listens on; empty is every address")
		webhookPort    = flag.Int("webhook-port", 9443, "port the webhook server listens on")
		certDir        = flag.String("cert-dir", "/etc/mvm-controller/tls", "directory of the webhook server's certificate and key, read again whenever they change")
		certName       = flag.String("cert-name", "tls.crt", "the certificate's file name in --cert-dir")
		keyName        = flag.String("key-name", "tls.key", "the key's file name in --cert-dir")
		metricsAddress = flag.String("metrics-bind-address", ":8080", "address of the Prometheus metrics; 0 serves none")
		healthAddress  = flag.String("health-probe-bind-address", ":8081", "address of /healthz and /readyz; 0 serves none")
	)
	flag.Parse()

	handler := slog.NewJSONHandler(os.Stderr, nil)
	logger := slog.New(handler)
	ctrl.SetLogger(logr.FromSlogHandler(handler))

	restConfig, err := ctrl.GetConfig()
	if err != nil {
		logger.Error("read the cluster's configuration", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err = app.Run(ctx, restConfig, app.Config{
		MaxSandboxes:      *maxSandboxes,
		RuntimeClasses:    splitNames(*runtimeClasses),
		ImageCheckTimeout: *imageTimeout,
		RegistryCAFile:    *registryCAFile,
		WebhookHost:       *webhookHost,
		WebhookPort:       *webhookPort,
		CertDir:           *certDir,
		CertName:          *certName,
		KeyName:           *keyName,
		MetricsAddress:    *metricsAddress,
		HealthAddress:     *healthAddress,
	})
	if err != nil {
		logger.Error("mvm-controller stopped", "error", err)
		stop()
		os.Exit(1)
	}
}

// splitNames splits a comma-separated list, trimming each name and keeping empty ones, which the
// configuration then refuses.
func splitNames(list string) []string {
	if list == "" {
		return nil
	}
	names := strings.Split(list, ",")
	for i, name := range names {
		names[i] = strings.TrimSpace(name)
	}
	return names
}
