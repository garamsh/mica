//go:build kubernetes_real

package kubernetes_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/garamsh/sluice/tokenapi/tokenv1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	appHost = "app.outside.svc.cluster.local"
	// appURL is the app's by http://: the gateway goes on over TLS itself where it puts a token in.
	appURL         = "http://" + appHost + "/"
	appPlaceholder = "Authorization: Bearer {sandbox-route:app}"
	// gatewayBefore is the gateway MICA pinned last that knows no container.
	gatewayBefore = "registry.garam.sh/sluice:v0.1.0-dev.12@sha256:3390dc7867542a15099af2b381ee1352aa0ca2dba09a1fda4f9da1d04782c3f1"
	// gatewayShared is a directory of the node's that the gateway sees at the same path.
	gatewayShared = "/run/sluice/e2e"
	// modelHost is the app's too, which answers with the key it is given.
	modelHost = "model.outside.svc.cluster.local"
	noModel   = "the workspace binds no llm secret of that name"
)

// A container uses its policy's connections and model APIs by its door (ADR 0261 items 2 and 10 to
// 12). The token broker is the test's own: it is told the container the API server names, whatever the
// container sends, and with a broker or a gateway from before containers a door gets no token while a
// VM gets its own.
func TestContainerConnections(t *testing.T) {
	makeNamespaces(t)
	b := serveBroker(t)
	serveApp(t)
	registerModel(t, modelHost)
	hosts := []string{appHost}
	app := []object{{"name": "app", "hosts": hosts}}
	givePolicy := func(namespace, name string, spec object) {
		apply(t, object{"apiVersion": "sandbox.garam.sh/v1alpha1", "kind": "EgressPolicy", "metadata": object{"name": name, "namespace": namespace}, "spec": spec})
	}
	whole := object{"hosts": hosts, "connections": app, "routes": []string{"a-model"}}
	for _, p := range []struct {
		namespace, name string
		spec            object
	}{
		{bodies, "one", whole},
		{bodies, "two", object{"hosts": hosts, "connections": app}},
		{bodies, "plain", object{"hosts": hosts}},
		{"default", "app", object{"hosts": hosts, "connections": app}},
	} {
		givePolicy(p.namespace, p.name, p.spec)
	}
	runGateway := takeGateway(t)
	runGateway("")

	describeOnFailure(t, "connected")
	apply(t, object{"apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox",
		"metadata": object{"name": "connected", "annotations": object{"sandbox.garam.sh/principal": "someone"}},
		"spec": object{"operatingMode": "Running", "podTemplate": object{
			"metadata": object{"annotations": object{"sandbox.garam.sh/egress-policy": "app"}}, "spec": podSpec(busybox, 1000, ""),
		}}})
	t.Cleanup(func() {
		must(t, "kubectl", "delete", "sandbox", "connected", "--ignore-not-found")
		must(t, "kubectl", "delete", "egresspolicy", "app")
	})
	ready(t, "connected")
	uid := startBody(t, "body", bodySpec("one"))
	giveAsk(t, "body")

	t.Run("a broker from before containers refuses a door and serves a VM", func(t *testing.T) {
		requireVMToken(t)
		asked := b.askedSince(0)
		eventually(t, "the gateway says what the broker answered", func() error {
			if got := askApp(t, "body", "one"); !strings.Contains(got, "the token broker refused the connection to the workspace") {
				return fmt.Errorf("the gateway answers %q", got)
			}
			return nil
		})
		requireAskedFor(t, b.askedSince(len(asked)), uid, "one")
	})

	b.learnContainers()
	t.Run("each container has a token of its own", func(t *testing.T) {
		requireToken(t, "body", "one", uid)
		requireToken(t, "body", "two", uid)
		requireVMToken(t)
	})

	t.Run("nothing a container sends changes whom the broker is told", func(t *testing.T) {
		must(t, "kubectl", "-n", bodies, "annotate", "pod", "body", "sandbox.garam.sh/principal=someone", "sandbox.garam.sh/egress-policy=two")
		for _, header := range []string{
			"X-Container: " + uid + "/two", "X-Pod-Uid: another", "X-Workspace: uid-of-another", "X-Sandbox: default/connected",
			"X-Forwarded-For: 10.77.0.2", "Forwarded: for=10.77.0.2", "Proxy-Authorization: Basic dHdvOnR3bw==", "Via: 1.1 two", "Baggage: container=two",
		} {
			before := len(b.askedSince(0))
			got := askWith(t, "body", "one", "-header", appPlaceholder, "-header", header, appURL, doorPath+"/gateway.sock")
			assert.Equal(t, given(boxToken(uid, "one")), got, header)
			requireAskedFor(t, b.askedSince(before), uid, "one")
		}
	})

	t.Run("a program trusts the gateway for the app by ca.pem", func(t *testing.T) {
		requireTrust(t, uid)
		assert.Contains(t, askWith(t, "body", "one", "-header", appPlaceholder, "https://"+appHost+"/", doorPath+"/gateway.sock"), "certificate", "the control: without it the program trusts nobody")
	})

	t.Run("a container has its policy's model API at llm.sock", func(t *testing.T) {
		requireModel(t, "body", "one", given("a-key-of-this-test"))
		requireModel(t, "body", "two", noModel)
	})

	t.Run("what a policy no longer names is taken from a container that runs", func(t *testing.T) {
		givePolicy(bodies, "one", object{"hosts": hosts, "routes": whole["routes"]})
		requireNoCertificate(t, "body")
		before := len(b.askedSince(0))
		assert.NotContains(t, askApp(t, "body", "one"), "token.")
		assert.Empty(t, b.askedSince(before), "the broker is not asked")
		requireModel(t, "body", "one", given("a-key-of-this-test"))
		requireToken(t, "body", "two", uid)

		givePolicy(bodies, "one", object{"hosts": hosts, "connections": app})
		requireModel(t, "body", "one", noModel)
		requireToken(t, "body", "one", uid)
		requireTrust(t, uid)

		givePolicy(bodies, "one", whole)
		requireModel(t, "body", "one", given("a-key-of-this-test"))
	})

	t.Run("a container that runs has the model's key as its Secret holds it", func(t *testing.T) {
		giveModelKey(t, "another-key")
		requireModel(t, "body", "one", given("another-key"))
		must(t, "kubectl", "-n", "mica-gateway", "delete", "secret", "a-model")
		requireModel(t, "body", "one", noModel)
		requireToken(t, "body", "one", uid)
		giveModelKey(t, "a-key-of-this-test")
		requireModel(t, "body", "one", given("a-key-of-this-test"))
		requireRestarts(t, "body", "0 0 0")
	})

	plain := bodySpec("plain")
	plain["volumes"].([]object)[2] = door("two", "plain")
	t.Run("a gateway from before containers serves a VM, and a door but for its connections", func(t *testing.T) {
		runGateway(gatewayBefore)
		before := len(b.askedSince(0))
		requireVMToken(t)
		requireModel(t, "body", "one", given("a-key-of-this-test"))
		assert.NotContains(t, askApp(t, "body", "one"), "token.")
		for _, r := range b.askedSince(before) {
			assert.NotNil(t, r.GetWorkspace().GetSandbox(), "the broker is asked for the VM alone")
		}

		applyBody(t, "waits", bodySpec("one"))
		eventually(t, "the Pod's events say why it waits", func() error {
			events := must(t, "kubectl", "-n", bodies, "get", "events", "--field-selector", "involvedObject.name=waits", "-o", "jsonpath={.items[*].message}")
			if !strings.Contains(events, "names connections, which the gateway on this node gives a container from release v0.1.0-dev.16") {
				return fmt.Errorf("the events are %q", events)
			}
			return nil
		})
		assert.Equal(t, "Pending", must(t, "kubectl", "-n", bodies, "get", "pod", "waits", "-o", "jsonpath={.status.phase}"))
		startBody(t, "plain", plain)
		requireNoCertificate(t, "plain")
	})

	t.Run("the Pod that waited has its tokens once the gateway knows containers", func(t *testing.T) {
		runGateway("")
		readyBody(t, "waits")
		giveAsk(t, "waits")
		requireToken(t, "waits", "one", must(t, "kubectl", "-n", bodies, "get", "pod", "waits", "-o", "jsonpath={.metadata.uid}"))
		requireToken(t, "body", "one", uid)
		requireVMToken(t)
		requireTrust(t, uid)
		requireRestarts(t, "body", "0 0 0")
	})

	// TestContainerSockets shows the same of a door that carries plain hosts.
	t.Run("a container has its tokens, ca.pem and model API after each part starts again", func(t *testing.T) {
		works := func(after string) {
			t.Helper()
			t.Log("after", after)
			requireToken(t, "body", "one", uid)
			requireToken(t, "body", "two", uid)
			requireTrust(t, uid)
			requireModel(t, "body", "one", given("a-key-of-this-test"))
		}
		restartGateway(t)
		works("the gateway started again")
		back := takeNodeAgentAway(t)
		works("the node agent went away")
		back()
		works("the node agent came back")
		requireRestarts(t, "body", "0 0 0")

		// The node starts again with the Pod body alone.
		must(t, "kubectl", "delete", "sandbox", "connected", "--timeout=100s")
		must(t, "kubectl", "-n", bodies, "delete", "pod", "waits", "plain", "--timeout=100s")
		restartNode(t)
		works("the node started again")
	})

	t.Run("a Pod made again under the same name is another box", func(t *testing.T) {
		must(t, "kubectl", "-n", bodies, "delete", "pod", "body", "--timeout=100s")
		again := startBody(t, "body", bodySpec("one"))
		giveAsk(t, "body")
		require.NotEqual(t, uid, again)
		requireToken(t, "body", "one", again)
	})
}

// broker is a token broker that gives each box a token that names it and is used once. It keeps what
// it was asked.
type broker struct {
	tokenv1.UnimplementedTokenBrokerServer

	mu sync.Mutex
	// containers is whether it knows a container. One from before finds no Sandbox in the request and
	// refuses it.
	containers bool
	asked      []*tokenv1.IssueTokenRequest
	// answers are what a container is given for the connections they are of, in place of a token that
	// names it.
	answers map[string]*tokenv1.IssueTokenResponse
}

func (b *broker) IssueToken(_ context.Context, r *tokenv1.IssueTokenRequest) (*tokenv1.IssueTokenResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asked = append(b.asked, r)
	sandbox, container := r.GetWorkspace().GetSandbox(), r.GetWorkspace().GetContainer()
	if a, ok := b.answers[r.GetConnection()]; ok && container != nil {
		return &tokenv1.IssueTokenResponse{AccessToken: a.GetAccessToken(), Hosts: a.GetHosts(), Header: a.GetHeader(),
			ExpiresAt: timestamppb.New(time.Now().Add(50 * time.Millisecond))}, nil
	}
	var token string
	switch {
	case sandbox != nil:
		token = "token." + sandbox.GetNamespace() + "." + sandbox.GetName() + "." + r.GetPrincipal()
	case container != nil && b.containers:
		token = boxToken(container.GetPodUid(), container.GetName())
	default:
		return nil, status.Error(codes.PermissionDenied, "no such workspace")
	}
	return &tokenv1.IssueTokenResponse{
		AccessToken: token, Hosts: []string{appHost}, Header: &tokenv1.Header{Name: "Authorization", Scheme: "Bearer"},
		// The gateway asks anew for the next request.
		ExpiresAt: timestamppb.New(time.Now().Add(50 * time.Millisecond)),
	}, nil
}

func (b *broker) learnContainers() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.containers = true
}

// answer has the broker give a container a for the connection.
func (b *broker) answer(connection string, a *tokenv1.IssueTokenResponse) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.answers = map[string]*tokenv1.IssueTokenResponse{connection: a}
}

// askedSince answers what the broker was asked after its first n requests.
func (b *broker) askedSince(n int) []*tokenv1.IssueTokenRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.asked[n:len(b.asked):len(b.asked)]
}

func boxToken(uid, container string) string { return "token." + uid + "." + container }

// given is the answer of the app to a request with the token.
func given(token string) string { return fmt.Sprintf("200 the app was given %q", "Bearer "+token) }

// requireAskedFor requires that the broker was asked, and for the container of the Pod body alone.
func requireAskedFor(t *testing.T, asked []*tokenv1.IssueTokenRequest, uid, container string) {
	t.Helper()
	require.NotEmpty(t, asked)
	for _, r := range asked {
		c := r.GetWorkspace().GetContainer()
		assert.Equal(t, []string{"app", uid, container, bodies, "body"}, []string{r.GetConnection(), c.GetPodUid(), c.GetName(), c.GetNamespace(), c.GetPod()})
		assert.Nil(t, r.GetWorkspace().GetSandbox())
		assert.Empty(t, r.GetPrincipal())
	}
}

// serveBroker serves a broker to the gateway until the test ends.
func serveBroker(t *testing.T) *broker {
	t.Helper()
	require.NoError(t, os.MkdirAll(gatewayShared, 0o755))
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(gatewayShared)) })
	lis, err := net.Listen("unix", filepath.Join(gatewayShared, "broker.sock"))
	require.NoError(t, err)
	b, srv := &broker{}, grpc.NewServer()
	tokenv1.RegisterTokenBrokerServer(srv, b)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return b
}

// serveApp serves the program app in the namespace outside at the names of the app and of the model API,
// with a certificate of a root that is put where the gateway reads it.
func serveApp(t *testing.T) {
	t.Helper()
	root, certificate, key := certificates(t)
	require.NoError(t, os.WriteFile(filepath.Join(gatewayShared, "roots.pem"), []byte(root), 0o644))
	apply(t, object{"apiVersion": "v1", "kind": "Secret", "metadata": object{"name": "app", "namespace": "outside"}, "stringData": object{"tls.crt": certificate, "tls.key": key}})
	for _, name := range []string{"app", "model"} {
		apply(t, object{"apiVersion": "v1", "kind": "Service", "metadata": object{"name": name, "namespace": "outside"}, "spec": object{
			"selector": object{"app": "app"}, "ports": []object{{"port": 443, "targetPort": 8443}},
		}})
	}
	apply(t, object{"apiVersion": "v1", "kind": "Pod", "metadata": object{"name": "app", "namespace": "outside", "labels": object{"app": "app"}}, "spec": object{
		"terminationGracePeriodSeconds": 1,
		"volumes":                       []object{{"name": "tools", "emptyDir": object{}}, {"name": "tls", "secret": object{"secretName": "app"}}},
		"containers": []object{{
			"name": "main", "image": busybox, "readinessProbe": object{"tcpSocket": object{"port": 8443}},
			"command":      []string{"sh", "-c", "until [ -x /tools/app ]; do sleep 1; done; exec /tools/app :8443 /tls/tls.crt /tls/tls.key"},
			"volumeMounts": []object{{"name": "tools", "mountPath": "/tools"}, {"name": "tls", "mountPath": "/tls"}},
		}},
	}})
	must(t, "kubectl", "-n", "outside", "wait", "--for=jsonpath={.status.phase}=Running", "pod/app", "--timeout=100s")
	give(t, "outside", "app", "main", "app")
	must(t, "kubectl", "-n", "outside", "wait", "--for=condition=Ready", "pod/app", "--timeout=100s")
}

// certificates makes a root and a certificate of it for the app, in PEM.
func certificates(t *testing.T) (root, certificate, key string) {
	t.Helper()
	sign := func(c, parent *x509.Certificate, pub *ecdsa.PublicKey, by *ecdsa.PrivateKey) string {
		der, err := x509.CreateCertificate(rand.Reader, c, parent, pub, by)
		require.NoError(t, err)
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	newKey := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		return k
	}
	from, until := time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "the test's root"}, NotBefore: from, NotAfter: until,
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: appHost}, DNSNames: []string{appHost, modelHost}, NotBefore: from, NotAfter: until,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	caKey, leafKey := newKey(), newKey()
	der, err := x509.MarshalPKCS8PrivateKey(leafKey)
	require.NoError(t, err)
	return sign(ca, ca, &caKey.PublicKey, caKey), sign(leaf, ca, &leafKey.PublicKey, caKey), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// takeGateway answers what runs the gateway with the test's broker and root, of the image given or, for
// "", of the chart's. The test's end brings back the gateway as the chart has it.
func takeGateway(t *testing.T) func(image string) {
	t.Helper()
	asItWas := must(t, "kubectl", "-n", "mica-gateway", "get", "daemonset", "sluice", "-o", "jsonpath={.spec.template}")
	set := func(template any) {
		t.Helper()
		patch, err := json.Marshal([]object{{"op": "replace", "path": "/spec/template", "value": template}})
		require.NoError(t, err)
		must(t, "kubectl", "-n", "mica-gateway", "patch", "daemonset", "sluice", "--type=json", "-p", string(patch))
		must(t, "kubectl", "-n", "mica-gateway", "rollout", "status", "daemonset/sluice", "--timeout=200s")
	}
	t.Cleanup(func() { set(json.RawMessage(asItWas)) })
	return func(image string) {
		t.Helper()
		var template struct {
			Metadata object `json:"metadata"`
			Spec     object `json:"spec"`
		}
		require.NoError(t, json.Unmarshal([]byte(asItWas), &template))
		containers, ok := template.Spec["containers"].([]any)
		require.True(t, ok)
		sluice, ok := containers[0].(object)
		require.True(t, ok)
		args, ok := sluice["args"].([]any)
		require.True(t, ok)
		sluice["args"] = append(args, "--token-broker=unix://"+gatewayShared+"/broker.sock")
		sluice["env"] = []object{{"name": "SSL_CERT_FILE", "value": gatewayShared + "/roots.pem"}}
		if image != "" {
			sluice["image"] = image
		}
		set(template)
	}
}

// askWith runs the program ask in the container.
func askWith(t *testing.T, pod, container string, args ...string) string {
	t.Helper()
	out, _ := run("", "kubectl", append([]string{"-n", bodies, "exec", pod, "-c", container, "--", "/tools/ask"}, args...)...)
	return strings.TrimSpace(out)
}

// askApp asks the app by the container's door with the connection's placeholder.
func askApp(t *testing.T, pod, container string) string {
	t.Helper()
	return askWith(t, pod, container, "-header", appPlaceholder, appURL, doorPath+"/gateway.sock")
}

// requireToken requires that the app is given the token of the container of the Pod of uid.
func requireToken(t *testing.T, pod, container, uid string) {
	t.Helper()
	eventually(t, "the app is given the token of "+container, func() error {
		if got := askApp(t, pod, container); got != given(boxToken(uid, container)) {
			return fmt.Errorf("the answer is %q", got)
		}
		return nil
	})
}

// requireTrust requires that the container one of the Pod body, of uid, is given its token over https://
// by a program that trusts the door's ca.pem alone.
func requireTrust(t *testing.T, uid string) {
	t.Helper()
	eventually(t, "a program trusts the gateway by ca.pem", func() error {
		got := askWith(t, "body", "one", "-ca", doorPath+"/ca.pem", "-header", appPlaceholder, "https://"+appHost+"/", doorPath+"/gateway.sock")
		if got != given(boxToken(uid, "one")) {
			return fmt.Errorf("the answer is %q", got)
		}
		return nil
	})
}

// requireNoCertificate requires that the door of the Pod's container one has its sockets and no ca.pem.
func requireNoCertificate(t *testing.T, pod string) {
	t.Helper()
	eventually(t, "the door holds no certificate", func() error {
		out, err := run("", "kubectl", "-n", bodies, "exec", pod, "-c", "one", "--", "ls", doorPath)
		if held := strings.Fields(out); err != nil || !slices.Equal(held, []string{"gateway.sock", "llm.sock"}) {
			return fmt.Errorf("the door holds %q: %v", held, err)
		}
		return nil
	})
}

// requireModel requires the answer to the container's model request at its door, of the gateway or of
// the model API.
func requireModel(t *testing.T, pod, container, answer string) {
	t.Helper()
	eventually(t, "the gateway answers the model request of "+container, func() error {
		got := askWith(t, pod, container, "-direct", "-header", modelKey, "-post", strings.Replace(modelRequest, "another", "allowed", 1), "http://gateway"+modelPath, doorPath+"/llm.sock")
		if !strings.Contains(got, answer) {
			return fmt.Errorf("the gateway answers %q", got)
		}
		return nil
	})
}

// requireVMToken requires that the app is given the token of the Sandbox connected for its VM's
// request.
func requireVMToken(t *testing.T) {
	t.Helper()
	ask := fmt.Sprintf(`printf 'GET %s HTTP/1.1\r\nHost: %s\r\n%s\r\nConnection: close\r\n\r\n' | nc -w 10 10.77.255.1 3128`, appURL, appHost, appPlaceholder)
	eventually(t, "the app is given the VM's token", func() error {
		out, err := run("", "kubectl", "exec", "connected", "--", "sh", "-c", ask)
		if err == nil && !strings.Contains(out, `"Bearer token.default.connected.someone"`) {
			err = fmt.Errorf("the gateway answers %q", out)
		}
		return err
	})
}
