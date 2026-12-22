//go:build envtest_real

package tests_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/garamsh/mica/controller/internal/app"
	"github.com/garamsh/mica/controller/internal/webhook"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// agentSandboxCRDs is the CRD directory of the agent-sandbox module this module requires, so the
// API server serves the Sandbox the webhooks are written against.
func agentSandboxCRDs(t *testing.T) string {
	t.Helper()
	return filepath.Join(agentSandboxModule(t), "k8s", "crds")
}

// podRule is the rule of the webhooks on a Pod's create and update.
var podRule = admissionregistrationv1.RuleWithOperations{
	Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
	Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
}

// serviceAt is the clientConfig of the webhook served at path, which envtest points at the local
// server.
func serviceAt(path string) admissionregistrationv1.WebhookClientConfig {
	return admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{
		Namespace: "mica-system",
		Name:      "mica-controller",
		Path:      new(path),
	}}
}

// mutatingRegistration is a MutatingWebhookConfiguration of mica-controller's two mutating
// webhooks: the image pinning, called again when a later mutating webhook changes the Pod, and the
// pinning of a Pod restored from a SandboxSnapshot to its node.
func mutatingRegistration() *admissionregistrationv1.MutatingWebhookConfiguration {
	return &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "mica-controller"},
		Webhooks: []admissionregistrationv1.MutatingWebhook{{
			Name:                    "pod-images.mica.garam.sh",
			ClientConfig:            serviceAt(webhook.ImagePinPath),
			Rules:                   []admissionregistrationv1.RuleWithOperations{podRule},
			FailurePolicy:           ptr.To(admissionregistrationv1.Fail),
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			ReinvocationPolicy:      ptr.To(admissionregistrationv1.IfNeededReinvocationPolicy),
			TimeoutSeconds:          ptr.To[int32](10),
			AdmissionReviewVersions: []string{"v1"},
		}, {
			Name:         "pod-snapshot-node.mica.garam.sh",
			ClientConfig: serviceAt(webhook.SnapshotPinPath),
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
			}},
			FailurePolicy:           ptr.To(admissionregistrationv1.Fail),
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			AdmissionReviewVersions: []string{"v1"},
		}},
	}
}

// registration is a ValidatingWebhookConfiguration of mica-controller's four validating webhooks.
// The chart's own (#1112) is not here yet; envtest points this one's service at the local server.
func registration() *admissionregistrationv1.ValidatingWebhookConfiguration {
	hook := func(name, path string, rule admissionregistrationv1.RuleWithOperations) admissionregistrationv1.ValidatingWebhook {
		return admissionregistrationv1.ValidatingWebhook{
			Name:                    name,
			ClientConfig:            serviceAt(path),
			Rules:                   []admissionregistrationv1.RuleWithOperations{rule},
			FailurePolicy:           ptr.To(admissionregistrationv1.Fail),
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			AdmissionReviewVersions: []string{"v1"},
		}
	}
	return &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "mica-controller"},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			hook("pods.mica.garam.sh", webhook.PodPath, podRule),
			hook("pod-images.mica.garam.sh", webhook.ImagePath, podRule),
			hook("sandboxsnapshots.mica.garam.sh", webhook.SandboxSnapshotPath, admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{workspaceapi.GroupVersion.Group},
					APIVersions: []string{workspaceapi.GroupVersion.Version},
					Resources:   []string{"sandboxsnapshots"},
				},
			}),
			hook("sandboxes.mica.garam.sh", webhook.SandboxPath, admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{sandboxv1beta1.GroupVersion.Group},
					APIVersions: []string{sandboxv1beta1.GroupVersion.Version},
					Resources:   []string{"sandboxes"},
				},
			}),
		},
	}
}

// startCluster starts an API server with agent-sandbox's CRDs, the TrustPolicy CRD and the
// webhooks registered, runs mica-controller, trusting the
// registry certificate authorities of the PEM file registryCAFile when it is named, until the test
// ends, and returns a client of that API server with the RuntimeClasses mica-light, mica-computer
// and runc and the namespaces team-a and team-b in place.
func startCluster(t *testing.T, registryCAFile string) client.Client {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{agentSandboxCRDs(t), filepath.Join("..", "..", "lib", "workspaceapi", "trustpolicies.yaml"), filepath.Join("..", "..", "lib", "workspaceapi", "sandboxsnapshots.yaml")},
		ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			MutatingWebhooks:   []*admissionregistrationv1.MutatingWebhookConfiguration{mutatingRegistration()},
			ValidatingWebhooks: []*admissionregistrationv1.ValidatingWebhookConfiguration{registration()},
		},
	}
	restConfig, err := env.Start()
	require.NoError(t, err, "start envtest; KUBEBUILDER_ASSETS names its binaries")
	t.Cleanup(func() { assert.NoError(t, env.Stop()) })

	webhooks := env.WebhookInstallOptions
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- app.Run(ctx, restConfig, app.Config{
			RuntimeClasses:    []string{"mica-light", "mica-computer"},
			ImageCheckTimeout: 3 * time.Second,
			RegistryCAFile:    registryCAFile,
			WebhookHost:       webhooks.LocalServingHost,
			WebhookPort:       webhooks.LocalServingPort,
			CertDir:           webhooks.LocalServingCertDir,
			CertName:          "tls.crt",
			KeyName:           "tls.key",
			MetricsAddress:    "0",
			HealthAddress:     "0",
		})
	}()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})
	waitForWebhookServer(t, webhooks.LocalServingHost, webhooks.LocalServingPort, webhooks.LocalServingCAData, done)

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sandboxv1beta1.AddToScheme(scheme))
	require.NoError(t, workspaceapi.AddToScheme(scheme))
	c, err := client.New(restConfig, client.Options{Scheme: scheme})
	require.NoError(t, err)
	for _, name := range []string{"mica-light", "mica-computer", "runc"} {
		require.NoError(t, c.Create(context.Background(), &nodev1.RuntimeClass{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Handler:    name,
		}))
	}
	for _, name := range []string{"team-a", "team-b"} {
		require.NoError(t, c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	}
	return c
}

// waitForWebhookServer waits until the webhook server answers TLS with a certificate of envtest's
// authority, or fails the test when mica-controller stops first.
func waitForWebhookServer(t *testing.T, host string, port int, caData []byte, done <-chan error) {
	t.Helper()
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(caData))
	address := net.JoinHostPort(host, strconv.Itoa(port))
	deadline := time.Now().Add(30 * time.Second)
	for {
		dialer := &tls.Dialer{Config: &tls.Config{RootCAs: roots, ServerName: host}}
		conn, err := dialer.DialContext(context.Background(), "tcp", address)
		if err == nil {
			require.NoError(t, conn.Close())
			return
		}
		select {
		case runErr := <-done:
			require.FailNow(t, "mica-controller stopped before its webhook server answered", "%v", runErr)
		default:
		}
		require.True(t, time.Now().Before(deadline), "the webhook server did not answer at %s: %v", address, err)
		time.Sleep(100 * time.Millisecond)
	}
}

func pod(namespace, name, runtimeClass string, change func(*corev1.PodSpec)) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "registry.example/bot:1"}},
		},
	}
	if runtimeClass != "" {
		p.Spec.RuntimeClassName = new(runtimeClass)
	}
	if change != nil {
		change(&p.Spec)
	}
	return p
}

func withProbe(spec *corev1.PodSpec) {
	spec.Containers[0].ReadinessProbe = &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}},
	}
}

func withHostPath(spec *corev1.PodSpec) {
	spec.Volumes = append(spec.Volumes, corev1.Volume{
		Name:         "host",
		VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/lib"}},
	})
}

func withSecretEnv(spec *corev1.PodSpec) {
	spec.Containers[0].Env = append(spec.Containers[0].Env, corev1.EnvVar{
		Name: "TOKEN",
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "bot-token"},
			Key:                  "value",
		}},
	})
}

func withSecretVolume(spec *corev1.PodSpec) {
	spec.Volumes = append(spec.Volumes, corev1.Volume{
		Name:         "token",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "bot-token"}},
	})
}

func withEverything(spec *corev1.PodSpec) {
	withProbe(spec)
	withHostPath(spec)
	withSecretEnv(spec)
	withSecretVolume(spec)
}

func sandbox(namespace, name string) *sandboxv1beta1.Sandbox {
	s := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	s.Spec.PodTemplate.Spec = corev1.PodSpec{
		RuntimeClassName: new("mica-light"),
		Containers:       []corev1.Container{{Name: "main", Image: "registry.example/bot:1"}},
	}
	return s
}

func TestWebhooks_PodsOfAMicaRuntimeClass(t *testing.T) {
	c := startCluster(t, "")
	ctx := context.Background()

	refused := []struct {
		name   string
		change func(*corev1.PodSpec)
		field  string
	}{
		{"a probe", withProbe, "spec.containers[0].readinessProbe"},
		{"a hostPath volume", withHostPath, "spec.volumes[0].hostPath"},
		{"a secretKeyRef env", withSecretEnv, "spec.containers[0].env[0]"},
		{"a Secret volume", withSecretVolume, "spec.volumes[0].secret"},
	}
	for i, tt := range refused {
		t.Run("refuses "+tt.name, func(t *testing.T) {
			err := c.Create(ctx, pod("team-a", "refused-"+strconv.Itoa(i), "mica-light", tt.change))

			require.Error(t, err)
			assert.True(t, apierrors.IsForbidden(err), "%v", err)
			assert.Contains(t, err.Error(), tt.field)
			assert.NotContains(t, err.Error(), "bot-token")
		})
	}

	t.Run("allows one without them", func(t *testing.T) {
		require.NoError(t, c.Create(ctx, pod("team-a", "clean", "mica-computer", nil)))
	})

	t.Run("leaves a Pod of another RuntimeClass alone", func(t *testing.T) {
		require.NoError(t, c.Create(ctx, pod("team-a", "runc", "runc", withEverything)))
	})

	t.Run("leaves a Pod of no RuntimeClass alone", func(t *testing.T) {
		require.NoError(t, c.Create(ctx, pod("team-a", "default", "", withEverything)))
	})
}

func TestWebhooks_NoSandboxLimit(t *testing.T) {
	c := startCluster(t, "")

	for i := range 5 {
		require.NoError(t, c.Create(context.Background(), sandbox("team-a", "sandbox-"+strconv.Itoa(i))))
	}
}
