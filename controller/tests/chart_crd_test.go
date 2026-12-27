//go:build envtest_real

package tests_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

const (
	egressRoutesCRD   = "egressroutes.sandbox.garam.sh"
	modelProvidersCRD = "modelproviders.sandbox.garam.sh"
)

// TestChart_EveryCRDOfMICAsIsKeptFromDeletionAndPrune holds each CRD the chart renders to the two
// annotations that keep it: Helm reads the one, and an Argo CD prune reads only the other
// (ADR 0229).
func TestChart_EveryCRDOfMICAsIsKeptFromDeletionAndPrune(t *testing.T) {
	var names []string
	for _, o := range render(t, allOnValues...) {
		group, _, _ := unstructured.NestedString(o.Object, "spec", "group")
		if o.GetKind() != "CustomResourceDefinition" || group != "sandbox.garam.sh" {
			continue
		}
		names = append(names, o.GetName())
		assert.Equal(t, "keep", o.GetAnnotations()["helm.sh/resource-policy"], o.GetName())
		assert.Equal(t, "Prune=false", o.GetAnnotations()["argocd.argoproj.io/sync-options"], o.GetName())
	}
	assert.Contains(t, names, modelProvidersCRD)
	assert.NotContains(t, names, egressRoutesCRD)
}

// TestChart_AnUpgradeKeepsACRDTheChartHoldsNoMore installs a chart that holds an EgressRoute CRD,
// makes an EgressRoute, and upgrades to this chart: both are still there. The control is the same
// upgrade from a chart that marks no CRD kept, which deletes the CRD, so the upgrade is one that
// would.
func TestChart_AnUpgradeKeepsACRDTheChartHoldsNoMore(t *testing.T) {
	for _, c := range []struct {
		name string
		kept bool
	}{
		{"CRDs marked kept", true},
		{"control: CRDs not marked", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl, kubeconfig := startClusterWithKubeconfig(t)
			helm(t, kubeconfig, "install", "mica", oldChart(t, c.kept), "--namespace", releaseNamespace, "--create-namespace")
			waitEstablished(t, cl, egressRoutesCRD)
			route := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "sandbox.garam.sh/v1alpha1", "kind": "EgressRoute", "metadata": map[string]any{"name": "anthropic"}, "spec": map[string]any{}}}
			require.NoError(t, cl.Create(t.Context(), route))

			helm(t, kubeconfig, "upgrade", "mica", chartDir, "--namespace", releaseNamespace)

			waitEstablished(t, cl, modelProvidersCRD)
			var crd apiextensionsv1.CustomResourceDefinition
			err := cl.Get(t.Context(), client.ObjectKey{Name: egressRoutesCRD}, &crd)
			if !c.kept {
				assert.True(t, apierrors.IsNotFound(err) || err == nil && crd.DeletionTimestamp != nil, "the CRD is deleted: %v", err)
				return
			}
			require.NoError(t, err)
			assert.Nil(t, crd.DeletionTimestamp)
			assert.NoError(t, cl.Get(t.Context(), client.ObjectKey{Name: "anthropic"}, route.DeepCopy()), "the EgressRoute is still read")
		})
	}
}

// TestChart_UpgradesOverAModelProviderCRDAppliedByHand applies the ModelProvider CRD on its own, as
// docs/operations/cluster-install.md has an operator do before the upgrade, with the label and
// annotations it gives, and upgrades. The control is the CRD without them, which Helm refuses to
// take over.
func TestChart_UpgradesOverAModelProviderCRDAppliedByHand(t *testing.T) {
	for _, c := range []struct {
		name  string
		owned bool
	}{
		{"with Helm's ownership marks", true},
		{"control: without them", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl, kubeconfig := startClusterWithKubeconfig(t)
			helm(t, kubeconfig, "install", "mica", oldChart(t, true), "--namespace", releaseNamespace, "--create-namespace")

			b, err := os.ReadFile(filepath.Join(chartDir, "files", "crds", "modelproviders.yaml"))
			require.NoError(t, err)
			var crd apiextensionsv1.CustomResourceDefinition
			require.NoError(t, yaml.Unmarshal(b, &crd))
			if c.owned {
				crd.Labels = map[string]string{"app.kubernetes.io/managed-by": "Helm"}
				crd.Annotations = map[string]string{"meta.helm.sh/release-name": "mica", "meta.helm.sh/release-namespace": releaseNamespace}
			}
			require.NoError(t, cl.Create(t.Context(), &crd))
			waitEstablished(t, cl, modelProvidersCRD)

			out, err := runHelm(kubeconfig, "upgrade", "mica", chartDir, "--namespace", releaseNamespace)
			if !c.owned {
				require.Error(t, err)
				assert.Contains(t, out, "ownership")
				return
			}
			assert.NoError(t, err, out)
		})
	}
}

// oldChart is a copy of the chart that holds an EgressRoute CRD and no ModelProvider CRD, as a
// release before this one does; with kept false it marks no CRD to be kept.
func oldChart(t *testing.T, kept bool) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, os.DirFS(chartDir)))
	require.NoError(t, os.Remove(filepath.Join(dir, "files", "crds", "modelproviders.yaml")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "files", "crds", "egressroutes.yaml"), []byte(`apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: egressroutes.sandbox.garam.sh
spec:
  group: sandbox.garam.sh
  scope: Cluster
  names: {kind: EgressRoute, listKind: EgressRouteList, plural: egressroutes, singular: egressroute}
  versions:
    - name: v1alpha1
      served: true
      storage: true
      schema:
        openAPIV3Schema: {type: object, x-kubernetes-preserve-unknown-fields: true}
`), 0o600))
	if !kept {
		path := filepath.Join(dir, "templates", "crds.yaml")
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		unmarked := strings.Replace(string(b), `"helm.sh/resource-policy" "keep" `, "", 1)
		require.NotEqual(t, string(b), unmarked)
		require.NoError(t, os.WriteFile(path, []byte(unmarked), 0o600))
	}
	return dir
}

// startClusterWithKubeconfig is startBareCluster with a kubeconfig of an administrator, for helm.
func startClusterWithKubeconfig(t *testing.T) (client.Client, string) {
	t.Helper()
	env := &envtest.Environment{}
	restConfig, err := env.Start()
	require.NoError(t, err, "start envtest; KUBEBUILDER_ASSETS names its binaries")
	t.Cleanup(func() { assert.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	cl, err := client.New(restConfig, client.Options{Scheme: scheme})
	require.NoError(t, err)
	user, err := env.AddUser(envtest.User{Name: "helm", Groups: []string{"system:masters"}}, restConfig)
	require.NoError(t, err)
	b, err := user.KubeConfig()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return cl, path
}

func runHelm(kubeconfig string, args ...string) (string, error) {
	out, err := exec.CommandContext(context.Background(), "helm", append(args, "--kubeconfig", kubeconfig)...).CombinedOutput()
	return string(out), err
}

func helm(t *testing.T, kubeconfig string, args ...string) {
	t.Helper()
	out, err := runHelm(kubeconfig, args...)
	require.NoError(t, err, "helm %v: %s", args, out)
}
