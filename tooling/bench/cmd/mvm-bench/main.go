// Command mvm-bench measures the latency of a Machine API, or of Sandboxes through the API server
// and the node API: the cold scenario times a Machine's whole life from its create call until its
// first exec answer comes back, and the resume scenario times waking a sleeping one, from its wake
// call until its first exec answer comes back. On Sandboxes the disk scenario times a wake from the
// node's disk the same way, and the traffic scenario a wake by a connection to the Sandbox's wake
// port, until the guest's first byte. It writes a JSON report of the per-scenario statistics, by
// the nearest-rank method, to -out or to stdout.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/tooling/bench/internal/bench"
)

// The backends mvm-bench runs on.
const (
	backendMachine = "machine"
	backendSandbox = "sandbox"
)

// scenariosOf is the scenarios each backend runs.
var scenariosOf = map[string][]string{
	backendMachine: {bench.ScenarioCold, bench.ScenarioResume},
	backendSandbox: {bench.ScenarioCold, bench.ScenarioResume, bench.ScenarioDisk, bench.ScenarioTraffic},
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("mvm-bench", flag.ContinueOnError)
	fs.SetOutput(errOut)
	backend := fs.String("backend", backendMachine, "\"machine\", a Machine API at -url, or \"sandbox\", Sandboxes through the API server and the node API")
	url := fs.String("url", "", "the machine backend's Machine API https URL, such as https://10.0.0.1:7600")
	kubeconfig := fs.String("kubeconfig", "", "the sandbox backend's kubeconfig; left out, $KUBECONFIG, ~/.kube/config or the Pod's own ServiceAccount")
	namespace := fs.String("namespace", "", "the namespace the sandbox backend makes its Sandboxes in; left out, the kubeconfig's")
	runtimeClass := fs.String("runtime-class", "mvmd-light", "the RuntimeClass of the sandbox backend's Sandboxes")
	token := fs.String("token", "", "a file holding the bearer token the sandbox backend sends the node API, such as a ServiceAccount token of audience mvmd-node-api")
	wakePort := fs.String("wake-port", "", "nodePort:guestPort the traffic scenario's Sandbox is woken through; the guest port must answer a connection")
	cert := fs.String("cert", "", "the caller's TLS certificate for the Machine API or the node API; with -key the client speaks mTLS, without them plain TLS")
	key := fs.String("key", "", "the caller's TLS key; with -cert the client speaks mTLS")
	ca := fs.String("ca", "", "the PEM that issued the Machine API's or the node API's certificate; left out, the system roots judge it")
	image := fs.String("image", "", "the benchmark Machine's image, repository@sha256:<64 hex digits>")
	cpu := fs.Uint64("cpu", 1, "the benchmark Machine's CPUs")
	memory := fs.Uint64("memory-bytes", 256<<20, "the benchmark Machine's memory in bytes")
	rootDisk := fs.Uint64("root-disk-bytes", 1<<30, "the machine backend's Machine's root disk in bytes")
	runs := fs.Int("runs", 10, "how many runs each scenario does")
	scenario := fs.String("scenario", "both", "the scenarios that run, comma-separated: cold, resume, and on the sandbox backend disk and traffic; \"both\" is cold,resume")
	outPath := fs.String("out", "", "where the JSON report goes; left out, the report goes to stdout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	usage := func(msg string) int {
		fmt.Fprintln(errOut, "mvm-bench:", msg)
		return 2
	}
	known, ok := scenariosOf[*backend]
	if !ok {
		return usage("-backend is machine or sandbox")
	}
	chosen := strings.Split(*scenario, ",")
	if *scenario == "both" {
		chosen = []string{bench.ScenarioCold, bench.ScenarioResume}
	}
	for _, sc := range chosen {
		if !slices.Contains(known, sc) {
			return usage(fmt.Sprintf("-scenario %q: the %s backend runs %s", sc, *backend, strings.Join(known, ", ")))
		}
	}
	switch *backend {
	case backendMachine:
		if *url == "" {
			return usage("-url is required")
		}
	case backendSandbox:
		if slices.Contains(chosen, bench.ScenarioTraffic) {
			if *wakePort == "" {
				return usage("-wake-port is required for the traffic scenario")
			}
			if _, err := bench.ParseWakePort(*wakePort); err != nil {
				return usage(err.Error())
			}
		}
	}
	if *image == "" {
		return usage("-image is required")
	}
	if (*cert == "") != (*key == "") {
		return usage("-cert and -key are given together")
	}
	if *cpu > math.MaxUint32 {
		return usage("-cpu is at most 4294967295")
	}
	if *runs < 1 {
		return usage("-runs is at least 1")
	}
	spec := machineapi.Spec{Image: *image, CPU: uint32(*cpu), MemoryBytes: *memory, RootDiskBytes: *rootDisk}
	if err := spec.Check(); err != nil {
		return usage(err.Error())
	}

	conf, err := tlsConfig(*cert, *key, *ca)
	if err != nil {
		return usage(err.Error())
	}
	httpClient := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: conf}}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	benchSpec := bench.Spec{Image: spec.Image, CPU: spec.CPU, MemoryBytes: spec.MemoryBytes, RootDiskBytes: spec.RootDiskBytes}
	report := bench.Report{Backend: *backend}
	var b bench.Backend
	switch *backend {
	case backendMachine:
		client, err := machineapi.New(*url, httpClient)
		if err != nil {
			return usage(err.Error())
		}
		info, err := client.Info(ctx)
		if err != nil {
			fmt.Fprintln(errOut, "mvm-bench: the server's info:", err)
			return 1
		}
		report.Info = &bench.Info{Version: info.Version, SpecRelease: info.SpecRelease}
		b = bench.NewMachineAPI(client)
	case backendSandbox:
		sb, err := sandboxBackend(*kubeconfig, *namespace, *runtimeClass, *token, httpClient)
		if err != nil {
			fmt.Fprintln(errOut, "mvm-bench:", err)
			return 1
		}
		b = sb
	}

	for _, sc := range chosen {
		switch sc {
		case bench.ScenarioCold:
			report.Cold = bench.RunCold(ctx, b, benchSpec, *runs)
		case bench.ScenarioResume:
			report.Resume = bench.RunResume(ctx, b, benchSpec, *runs)
		case bench.ScenarioDisk:
			report.Disk = bench.RunDisk(ctx, b.(bench.DiskBackend), benchSpec, *runs)
		case bench.ScenarioTraffic:
			trafficSpec := benchSpec
			trafficSpec.WakePort = *wakePort
			report.Traffic = bench.RunTraffic(ctx, b.(bench.TrafficBackend), trafficSpec, *runs)
		}
	}

	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fmt.Fprintln(errOut, "mvm-bench:", err)
		return 1
	}
	data = append(data, '\n')
	if *outPath == "" {
		if _, err := out.Write(data); err != nil {
			fmt.Fprintln(errOut, "mvm-bench:", err)
			return 1
		}
		return 0
	}
	if err := os.WriteFile(*outPath, data, 0o644); err != nil {
		fmt.Fprintln(errOut, "mvm-bench:", err)
		return 1
	}
	return 0
}

// tlsConfig answers the TLS the client speaks: TLS 1.3, the caller's certificate when cert and key
// name one, and the issuer in ca, when given, as the only root.
func tlsConfig(cert, key, ca string) (*tls.Config, error) {
	conf := &tls.Config{MinVersion: tls.VersionTLS13}
	if cert != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, err
		}
		conf.Certificates = []tls.Certificate{pair}
	}
	if ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s holds no certificate", ca)
		}
		conf.RootCAs = pool
	}
	return conf, nil
}

// sandboxBackend answers the sandbox backend: the API server of kubeconfig, or of the loading
// rules' default when it is empty, in namespace or the kubeconfig's own, and the node API called
// through nodeClient with the bearer token in the file tokenPath, when given.
func sandboxBackend(kubeconfig, namespace, runtimeClass, tokenPath string, nodeClient *http.Client) (*bench.Sandbox, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{})
	conf, err := loader.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("the API server's configuration: %w", err)
	}
	if namespace == "" {
		if namespace, _, err = loader.Namespace(); err != nil {
			return nil, fmt.Errorf("the kubeconfig's namespace: %w", err)
		}
	}
	dyn, err := dynamic.NewForConfig(conf)
	if err != nil {
		return nil, err
	}
	core, err := corev1client.NewForConfig(conf)
	if err != nil {
		return nil, err
	}
	var token string
	if tokenPath != "" {
		data, err := os.ReadFile(tokenPath)
		if err != nil {
			return nil, err
		}
		token = strings.TrimSpace(string(data))
	}
	return bench.NewSandbox(dyn, core, bench.NewNodeAPI(nodeClient, token), namespace, runtimeClass), nil
}
