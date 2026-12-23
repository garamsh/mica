// Package app is mica-controller's composition site: it builds the controller manager, its webhook
// server and the handlers, and runs them. cmd/mica-controller calls it, and so does the envtest
// suite in tests/, so that suite exercises the wiring the binary ships.
package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/garamsh/mica/controller/internal/imagecheck"
	imagekube "github.com/garamsh/mica/controller/internal/imagecheck/kube"
	"github.com/garamsh/mica/controller/internal/imagecheck/oci"
	"github.com/garamsh/mica/controller/internal/podcheck"
	"github.com/garamsh/mica/controller/internal/releasemark"
	"github.com/garamsh/mica/controller/internal/snapshotref"
	snapshotkube "github.com/garamsh/mica/controller/internal/snapshotref/kube"
	"github.com/garamsh/mica/controller/internal/snapshotrelease"
	"github.com/garamsh/mica/controller/internal/suspendrelease"
	"github.com/garamsh/mica/controller/internal/webhook"
	"github.com/garamsh/mica/lib/release"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// Config is what the operator sets on mica-controller.
type Config struct {
	// RuntimeClasses names the RuntimeClasses whose Pods the Pod and image webhooks judge.
	RuntimeClasses []string
	// ImageCheckTimeout bounds the registry calls of one Pod's image check; it stays below the
	// image webhooks' timeoutSeconds.
	ImageCheckTimeout time.Duration
	// RegistryCAFile, when set, names a PEM file of certificate authorities trusted for registries
	// beside the system's.
	RegistryCAFile string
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
	if len(c.RuntimeClasses) == 0 {
		errs = append(errs, errors.New("no RuntimeClass is named"))
	}
	for _, name := range c.RuntimeClasses {
		if name == "" {
			errs = append(errs, errors.New("a RuntimeClass name is empty"))
		}
	}
	if c.ImageCheckTimeout <= 0 {
		errs = append(errs, fmt.Errorf("the image check's timeout %s is not above 0", c.ImageCheckTimeout))
	}
	if c.WebhookPort < 1 || c.WebhookPort > 65535 {
		errs = append(errs, fmt.Errorf("the webhook port %d is not a TCP port", c.WebhookPort))
	}
	if c.CertDir == "" || c.CertName == "" || c.KeyName == "" {
		errs = append(errs, errors.New("the webhook's certificate directory, certificate and key are each named"))
	}
	return errors.Join(errs...)
}

// podMapper answers a Pod's mapping itself: the cache asks for it as the
// manager is made, to select the Pods it holds, and the webhooks serve while
// the API server is not reached.
type podMapper struct{ meta.RESTMapper }

func (m podMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	if gk != corev1.SchemeGroupVersion.WithKind("Pod").GroupKind() {
		return m.RESTMapper.RESTMapping(gk, versions...)
	}
	return &meta.RESTMapping{
		Resource:         corev1.SchemeGroupVersion.WithResource("pods"),
		GroupVersionKind: corev1.SchemeGroupVersion.WithKind("Pod"),
		Scope:            meta.RESTScopeNamespace,
	}, nil
}

func newRESTMapper(config *rest.Config, httpClient *http.Client) (meta.RESTMapper, error) {
	mapper, err := apiutil.NewDynamicRESTMapper(config, httpClient)
	return podMapper{mapper}, err
}

// Run serves the webhooks against the cluster restConfig reaches until ctx ends. Each webhook call
// is measured and traced as ADR 0161 says; workspace.md §mica-controller's telemetry catalogues it.
func Run(ctx context.Context, restConfig *rest.Config, cfg Config) error {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return fmt.Errorf("scheme: %w", err)
	}
	if err := workspaceapi.AddToScheme(scheme); err != nil {
		return fmt.Errorf("scheme: %w", err)
	}
	if err := sandboxv1beta1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("scheme: %w", err)
	}
	registryClient, err := newRegistryClient(cfg.RegistryCAFile)
	if err != nil {
		return fmt.Errorf("registry client: %w", err)
	}
	tel, err := newTelemetry(ctx)
	if err != nil {
		return err
	}
	defer shutdownTelemetry(ctx, tel)
	watchedPods, err := suspendrelease.PodsWatched()
	if err != nil {
		return fmt.Errorf("suspend release: %w", err)
	}
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Cache:                  cache.Options{ByObject: map[client.Object]cache.ByObject{&corev1.Pod{}: watchedPods}},
		MapperProvider:         newRESTMapper,
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: cfg.MetricsAddress},
		HealthProbeBindAddress: cfg.HealthAddress,
		// A controller's name is checked unique across the process, and Run
		// runs once per test of the envtest suite.
		Controller: config.Controller{SkipNameValidation: new(true)},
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
	hookAddress := net.JoinHostPort(cfg.WebhookHost, strconv.Itoa(cfg.WebhookPort))
	register := func(path string, hook http.Handler) {
		server.Register(path, instrumentHook(tel, hookAddress, path, hook))
	}
	classes := podcheck.NewChecker(cfg.RuntimeClasses)
	decoder := admission.NewDecoder(scheme)
	register(webhook.PodPath, &ctrlwebhook.Admission{Handler: webhook.NewPodHandler(classes, decoder)})
	reader := imagekube.NewReader(mgr.GetAPIReader())
	images := imagecheck.NewChecker(reader, reader, oci.New(registryClient), cfg.ImageCheckTimeout, time.Now)
	register(webhook.ImagePinPath, &ctrlwebhook.Admission{Handler: webhook.NewImagePinHandler(classes, images, decoder)})
	register(webhook.ImagePath, &ctrlwebhook.Admission{Handler: webhook.NewImageHandler(classes, images, decoder)})
	snapshots := snapshotref.NewChecker(snapshotkube.NewReader(mgr.GetAPIReader()))
	register(webhook.SandboxPath, &ctrlwebhook.Admission{Handler: webhook.NewSandboxHandler(snapshots)})
	register(webhook.SandboxSnapshotPath, &ctrlwebhook.Admission{Handler: webhook.NewSandboxSnapshotHandler(snapshots)})
	register(webhook.SnapshotPinPath, &ctrlwebhook.Admission{Handler: webhook.NewSnapshotPinHandler(classes, snapshots, decoder)})
	// The node agents read the controller's release from its RuntimeClasses
	// to check their release window (ADR 0188).
	if err := mgr.Add(manager.RunnableFunc(releasemark.Runnable(mgr.GetClient(), cfg.RuntimeClasses, release.Version(), 10*time.Second, slog.Default()))); err != nil {
		return fmt.Errorf("release mark: %w", err)
	}
	release := &snapshotrelease.Reconciler{Client: mgr.GetClient(), Events: mgr.GetEventRecorder("mica-controller")}
	if err := release.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("snapshot release: %w", err)
	}
	suspended := &suspendrelease.Reconciler{Client: mgr.GetClient(), Pods: mgr.GetAPIReader(), Events: mgr.GetEventRecorder("mica-controller")}
	if err := suspended.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("suspend release: %w", err)
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return fmt.Errorf("healthz: %w", err)
	}
	if err := mgr.AddReadyzCheck("webhook", server.StartedChecker()); err != nil {
		return fmt.Errorf("readyz: %w", err)
	}
	return mgr.Start(ctx)
}

// newRegistryClient is the HTTP client registries are reached with: the system's certificate
// authorities, and those of caFile when it is named.
func newRegistryClient(caFile string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" {
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("system certificate authorities: %w", err)
		}
		pemData, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		if !roots.AppendCertsFromPEM(pemData) {
			return nil, fmt.Errorf("%s holds no PEM certificate", caFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: transport}, nil
}
