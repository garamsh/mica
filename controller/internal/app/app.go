// Package app is mvm-controller's composition site: it builds the controller manager, its webhook
// server and the handlers, and runs them. cmd/mvm-controller calls it, and so does the envtest
// suite in tests/, so that suite exercises the wiring the binary ships.
package app

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/garamsh/mvmd/controller/internal/podcheck"
	"github.com/garamsh/mvmd/controller/internal/sandboxlimit"
	"github.com/garamsh/mvmd/controller/internal/sandboxlimit/kube"
	"github.com/garamsh/mvmd/controller/internal/webhook"
)

// Config is what the operator sets on mvm-controller.
type Config struct {
	// MaxSandboxes is the cluster's limit on Sandboxes, 0 for none.
	MaxSandboxes int
	// RuntimeClasses names the RuntimeClasses whose Pods the Pod webhook judges.
	RuntimeClasses []string
	// WebhookHost and WebhookPort are where the webhook server listens; an empty host is every
	// address.
	WebhookHost string
	WebhookPort int
	// CertDir holds the webhook server's certificate CertName and key KeyName. The server reads
	// them again whenever either file changes.
	CertDir  string
	CertName string
	KeyName  string
	// MetricsAddress and HealthAddress are where the Prometheus metrics and the healthz and
	// readyz endpoints are served; "0" serves none.
	MetricsAddress string
	HealthAddress  string
}

func (c Config) validate() error {
	var errs []error
	if c.MaxSandboxes < 0 {
		errs = append(errs, fmt.Errorf("the Sandbox limit is %d; it is 0 for none or above", c.MaxSandboxes))
	}
	if len(c.RuntimeClasses) == 0 {
		errs = append(errs, errors.New("no RuntimeClass is named"))
	}
	for _, name := range c.RuntimeClasses {
		if name == "" {
			errs = append(errs, errors.New("a RuntimeClass name is empty"))
		}
	}
	if c.WebhookPort < 1 || c.WebhookPort > 65535 {
		errs = append(errs, fmt.Errorf("the webhook port %d is not a TCP port", c.WebhookPort))
	}
	if c.CertDir == "" || c.CertName == "" || c.KeyName == "" {
		errs = append(errs, errors.New("the webhook's certificate directory, certificate and key are each named"))
	}
	return errors.Join(errs...)
}

// Run serves the webhooks against the cluster restConfig reaches until ctx ends.
func Run(ctx context.Context, restConfig *rest.Config, cfg Config) error {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return fmt.Errorf("scheme: %w", err)
	}
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: cfg.MetricsAddress},
		HealthProbeBindAddress: cfg.HealthAddress,
		WebhookServer: ctrlwebhook.NewServer(ctrlwebhook.Options{
			Host:     cfg.WebhookHost,
			Port:     cfg.WebhookPort,
			CertDir:  cfg.CertDir,
			CertName: cfg.CertName,
			KeyName:  cfg.KeyName,
		}),
	})
	if err != nil {
		return fmt.Errorf("manager: %w", err)
	}
	server := mgr.GetWebhookServer()
	limit := sandboxlimit.New(cfg.MaxSandboxes, kube.NewCounter(mgr.GetAPIReader()))
	server.Register(webhook.PodPath, &ctrlwebhook.Admission{
		Handler: webhook.NewPodHandler(podcheck.NewChecker(cfg.RuntimeClasses), admission.NewDecoder(scheme)),
	})
	server.Register(webhook.SandboxPath, &ctrlwebhook.Admission{Handler: webhook.NewSandboxHandler(limit)})
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return fmt.Errorf("healthz: %w", err)
	}
	if err := mgr.AddReadyzCheck("webhook", server.StartedChecker()); err != nil {
		return fmt.Errorf("readyz: %w", err)
	}
	return mgr.Start(ctx)
}
