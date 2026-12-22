package machine

import "time"

// ProbeKind is what a probe checks.
type ProbeKind int

const (
	// ProbeExec runs Argv in the guest and succeeds on exit code 0.
	ProbeExec ProbeKind = iota + 1
	// ProbeTCP connects to Port on the guest's loopback address.
	ProbeTCP
	// ProbeHTTPGet gets Path from Port on the guest's loopback address and
	// succeeds on a status from 200 to 399.
	ProbeHTTPGet
)

// Probe is a check of the workload the guest runs on a schedule from the
// entrypoint's start. A zero Period, Timeout or threshold takes the agent's
// default and is sent as unset, so that the Machine's record holds what the
// request said.
type Probe struct {
	Name string
	Kind ProbeKind
	// Argv is the program and its arguments of a ProbeExec.
	Argv []string
	// Port is the port of a ProbeTCP or ProbeHTTPGet.
	Port uint32
	// Path and Scheme are those of a ProbeHTTPGet; an empty Scheme is "http".
	Path   string
	Scheme string
	// InitialDelay is zero for none, which is also the default. Period and
	// Timeout are zero when the request set none.
	InitialDelay     time.Duration
	Period           time.Duration
	Timeout          time.Duration
	SuccessThreshold uint32
	FailureThreshold uint32
}

// ProbeStatus is where a probe is.
type ProbeStatus int

const (
	// ProbeUnknown is a probe that has not met a threshold, or one of which the
	// node holds no result.
	ProbeUnknown ProbeStatus = iota
	ProbePassing
	ProbeFailing
)

// ProbeResult is what the guest last sent of one probe.
type ProbeResult struct {
	// Container is the container whose probe this is, empty for one of the
	// Machine's own.
	Container string
	Name      string
	Status    ProbeStatus
	// ChangedAt is the guest's clock when Status last changed; zero while
	// Unknown.
	ChangedAt            time.Time
	ConsecutiveSuccesses uint32
	ConsecutiveFailures  uint32
	// LastFailure is why the most recent failed run failed, as text for
	// people. It never holds output of the workload.
	LastFailure string
	// LastOutput is the first 1 KiB of an exec probe's most recent run.
	LastOutput []byte
}

func (r ProbeResult) clone() ProbeResult {
	r.LastOutput = cloneNonEmpty(r.LastOutput)
	return r
}

// same reports whether r holds every field the node reports as o does.
func (r ProbeResult) same(o ProbeResult) bool {
	return r.Container == o.Container && r.Name == o.Name && r.Status == o.Status && r.ChangedAt.Equal(o.ChangedAt) &&
		r.ConsecutiveSuccesses == o.ConsecutiveSuccesses && r.ConsecutiveFailures == o.ConsecutiveFailures &&
		r.LastFailure == o.LastFailure && string(r.LastOutput) == string(o.LastOutput)
}

func cloneProbes(in []Probe) []Probe {
	out := cloneNonEmpty(in)
	for i := range out {
		out[i].Argv = cloneNonEmpty(out[i].Argv)
	}
	return out
}

// unknownProbes is one Unknown result for each probe, in order.
func unknownProbes(probes []Probe) []ProbeResult {
	out := make([]ProbeResult, len(probes))
	for i, p := range probes {
		out[i] = ProbeResult{Name: p.Name}
	}
	return out
}
