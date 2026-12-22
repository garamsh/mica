// Command mica-bench measures the latency of Sandboxes through the API server and the node API: the
// cold scenario times a Sandbox's whole life from its create call until its first exec answer comes
// back, the resume scenario times waking a sleeping one, from its wake call until its first exec
// answer comes back, the disk scenario a wake from the node's disk the same way, and the traffic
// scenario a wake by a connection to the Sandbox's wake port, until the guest's first byte, and the
// suspend scenario its return from Suspended, until its first exec answer. It writes a JSON report of the per-scenario statistics, by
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
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/garamsh/mica/tooling/bench/internal/bench"
)

// backendSandbox is the backend mica-bench runs on, as its report names it.
const backendSandbox = "sandbox"

// scenarios are the scenarios mica-bench runs.
var scenarios = []string{bench.ScenarioCold, bench.ScenarioResume, bench.ScenarioDisk, bench.ScenarioTraffic, bench.ScenarioSuspend}

// imageRef is the shape of -image.
var imageRef = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("mica-bench", flag.ContinueOnError)
	fs.SetOutput(errOut)
	kubeconfig := fs.String("kubeconfig", "", "the kubeconfig; left out, $KUBECONFIG, ~/.kube/config or the Pod's own ServiceAccount")
	namespace := fs.String("namespace", "", "the namespace the Sandboxes are made in; left out, the kubeconfig's")
	runtimeClass := fs.String("runtime-class", "mica-light", "the RuntimeClass of the Sandboxes")
	token := fs.String("token", "", "a file holding the bearer token sent to the node API, such as a ServiceAccount token of audience sandbox-node-api")
	wakePort := fs.String("wake-port", "", "nodePort:guestPort the traffic scenario's Sandbox is woken through; the guest port must answer a connection")
	cert := fs.String("cert", "", "the caller's TLS certificate for the node API; with -key the client speaks mTLS, without them plain TLS")
	key := fs.String("key", "", "the caller's TLS key; with -cert the client speaks mTLS")
	ca := fs.String("ca", "", "the PEM that issued the node API's certificate; left out, the system roots judge it")
	image := fs.String("image", "", "the benchmark Machine's image, repository@sha256:<64 hex digits>")
	cpu := fs.Uint64("cpu", 1, "the benchmark Machine's CPUs")
	memory := fs.Uint64("memory-bytes", 256<<20, "the benchmark Machine's memory in bytes")
	runs := fs.Int("runs", 10, "how many runs each scenario does")
	scenario := fs.String("scenario", "both", "the scenarios that run, comma-separated: cold, resume, disk, traffic and suspend; \"both\" is cold,resume")
	outPath := fs.String("out", "", "where the JSON report goes; left out, the report goes to stdout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	usage := func(msg string) int {
		fmt.Fprintln(errOut, "mica-bench:", msg)
		return 2
	}
	chosen := strings.Split(*scenario, ",")
	if *scenario == "both" {
		chosen = []string{bench.ScenarioCold, bench.ScenarioResume}
	}
	for _, sc := range chosen {
		if !slices.Contains(scenarios, sc) {
			return usage(fmt.Sprintf("-scenario %q: mica-bench runs %s", sc, strings.Join(scenarios, ", ")))
		}
	}
	if slices.Contains(chosen, bench.ScenarioTraffic) {
		if *wakePort == "" {
			return usage("-wake-port is required for the traffic scenario")
		}
		if _, err := bench.ParseWakePort(*wakePort); err != nil {
			return usage(err.Error())
		}
	}
	if *image == "" {
		return usage("-image is required")
	}
	if !imageRef.MatchString(*image) {
		return usage("-image is repository@sha256:<64 hex digits>")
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
	conf, err := tlsConfig(*cert, *key, *ca)
	if err != nil {
		return usage(err.Error())
	}
	httpClient := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: conf}}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	benchSpec := bench.Spec{Image: *image, CPU: uint32(*cpu), MemoryBytes: *memory}
	report := bench.Report{Backend: backendSandbox}
	b, err := sandboxBackend(*kubeconfig, *namespace, *runtimeClass, *token, httpClient)
	if err != nil {
		fmt.Fprintln(errOut, "mica-bench:", err)
		return 1
	}

	for _, sc := range chosen {
		switch sc {
		case bench.ScenarioCold:
			report.Cold = bench.RunCold(ctx, b, benchSpec, *runs)
		case bench.ScenarioResume:
			report.Resume = bench.RunResume(ctx, b, benchSpec, *runs)
		case bench.ScenarioDisk:
			report.Disk = bench.RunDisk(ctx, b, benchSpec, *runs)
		case bench.ScenarioTraffic:
			trafficSpec := benchSpec
			trafficSpec.WakePort = *wakePort
			report.Traffic = bench.RunTraffic(ctx, b, trafficSpec, *runs)
		case bench.ScenarioSuspend:
			report.Suspend = bench.RunSuspend(ctx, b, benchSpec, *runs)
		}
	}

	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fmt.Fprintln(errOut, "mica-bench:", err)
		return 1
	}
	data = append(data, '\n')
	if *outPath == "" {
		if _, err := out.Write(data); err != nil {
			fmt.Fprintln(errOut, "mica-bench:", err)
			return 1
		}
		return 0
	}
	if err := os.WriteFile(*outPath, data, 0o644); err != nil {
		fmt.Fprintln(errOut, "mica-bench:", err)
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
