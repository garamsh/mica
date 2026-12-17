// Command mvm-bench measures the latency of a Machine API: the cold scenario times a Machine's
// whole life from its create call until its first exec answer comes back, and the resume scenario
// times waking a stopped Machine, from its start call until its first exec answer comes back. It
// writes a JSON report of the per-scenario statistics, by the nearest-rank method, to -out or to
// stdout.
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
	"syscall"
	"time"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/tooling/bench/internal/bench"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("mvm-bench", flag.ContinueOnError)
	fs.SetOutput(errOut)
	url := fs.String("url", "", "the Machine API's https URL, such as https://10.0.0.1:7600")
	cert := fs.String("cert", "", "the caller's TLS certificate; with -key the client speaks mTLS, without them plain TLS")
	key := fs.String("key", "", "the caller's TLS key; with -cert the client speaks mTLS")
	ca := fs.String("ca", "", "the PEM that issued the server's certificate; left out, the system roots judge it")
	image := fs.String("image", "", "the benchmark Machine's image, repository@sha256:<64 hex digits>")
	cpu := fs.Uint64("cpu", 1, "the benchmark Machine's CPUs")
	memory := fs.Uint64("memory-bytes", 256<<20, "the benchmark Machine's memory in bytes")
	rootDisk := fs.Uint64("root-disk-bytes", 1<<30, "the benchmark Machine's root disk in bytes")
	runs := fs.Int("runs", 10, "how many runs each scenario does")
	scenario := fs.String("scenario", "both", "\"cold\", \"resume\" or \"both\": which scenarios run")
	outPath := fs.String("out", "", "where the JSON report goes; left out, the report goes to stdout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *url == "" {
		fmt.Fprintln(errOut, "mvm-bench: -url is required")
		return 2
	}
	if *image == "" {
		fmt.Fprintln(errOut, "mvm-bench: -image is required")
		return 2
	}
	if (*cert == "") != (*key == "") {
		fmt.Fprintln(errOut, "mvm-bench: -cert and -key are given together")
		return 2
	}
	if *cpu > math.MaxUint32 {
		fmt.Fprintln(errOut, "mvm-bench: -cpu is at most 4294967295")
		return 2
	}
	if *runs < 1 {
		fmt.Fprintln(errOut, "mvm-bench: -runs is at least 1")
		return 2
	}
	switch *scenario {
	case bench.ScenarioCold, bench.ScenarioResume, "both":
	default:
		fmt.Fprintln(errOut, "mvm-bench: -scenario is cold, resume or both")
		return 2
	}
	spec := machineapi.Spec{Image: *image, CPU: uint32(*cpu), MemoryBytes: *memory, RootDiskBytes: *rootDisk}
	if err := spec.Check(); err != nil {
		fmt.Fprintln(errOut, "mvm-bench:", err)
		return 2
	}

	conf := &tls.Config{MinVersion: tls.VersionTLS13}
	if *cert != "" {
		pair, err := tls.LoadX509KeyPair(*cert, *key)
		if err != nil {
			fmt.Fprintln(errOut, "mvm-bench:", err)
			return 2
		}
		conf.Certificates = []tls.Certificate{pair}
	}
	if *ca != "" {
		pem, err := os.ReadFile(*ca)
		if err != nil {
			fmt.Fprintln(errOut, "mvm-bench:", err)
			return 2
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			fmt.Fprintln(errOut, "mvm-bench:", *ca, "holds no certificate")
			return 2
		}
		conf.RootCAs = pool
	}
	client, err := machineapi.New(*url, &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: conf}})
	if err != nil {
		fmt.Fprintln(errOut, "mvm-bench:", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	info, err := client.Info(ctx)
	if err != nil {
		fmt.Fprintln(errOut, "mvm-bench: the server's info:", err)
		return 1
	}

	b := bench.NewMachineAPI(client)
	benchSpec := bench.Spec{Image: spec.Image, CPU: spec.CPU, MemoryBytes: spec.MemoryBytes, RootDiskBytes: spec.RootDiskBytes}
	report := bench.Report{Info: &bench.Info{Version: info.Version, SpecRelease: info.SpecRelease}}
	if *scenario != bench.ScenarioResume {
		report.Cold = bench.RunCold(ctx, b, benchSpec, *runs)
	}
	if *scenario != bench.ScenarioCold {
		report.Resume = bench.RunResume(ctx, b, benchSpec, *runs)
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
