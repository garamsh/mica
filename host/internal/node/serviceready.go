package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	v1alpha2 "github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// servicesReadyTimeout bounds the wait for the services of a template VM's
// baked plugins to listen, after which its snapshot is taken without them.
const servicesReadyTimeout = time.Minute

// guestTablesTimeout bounds one read of the guest's socket tables, so that a
// read that hangs is known as one that failed.
const guestTablesTimeout = 5 * time.Second

// maxGuestTable is the most bytes read of one socket table, which the guest's
// workload makes as long as it likes.
const maxGuestTable = 4 << 20

// The guest's socket tables, read as its first process sees them: every
// container of a Pod shares the VM's one network namespace. /proc/net is a
// link, which the Guest Agent's read refuses.
const (
	guestTCP  = "/proc/1/net/tcp"
	guestTCP6 = "/proc/1/net/tcp6"
	guestUnix = "/proc/1/net/unix"
)

// The marks of a listening socket in those tables: a TCP socket's state, and
// a UNIX socket's flags (__SO_ACCEPTCON).
const (
	tcpListen     = "0A"
	unixListening = "00010000"
)

// awaitServices waits until the machine listens on every address the plugins
// baked into job declare (plugin.Config.Listens), servicesTimeout passes or
// the machine no longer runs, which the readiness wait after it reports. It
// fails nothing: past the bound it logs what does not listen, or that the
// guest's tables could not be read, and the snapshot is taken as it is
// (ADR 0208).
func (t *Templates) awaitServices(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, id string, job templateJob) {
	if !slices.ContainsFunc(job.baked, func(r readyPlugin) bool { return len(r.pulled.config.Listens) > 0 }) {
		return
	}
	end := time.Now().Add(t.servicesTimeout)
	bound, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	var missing []string
	var unread error
	for first := true; ; first = false {
		short := time.Until(end) < guestTablesTimeout
		open, err := listening(bound, runtime, id)
		// A read the bound cut short does not replace what an earlier one found.
		// bound itself may not have ended yet: gRPC keeps the deadline too.
		if cut := short && status.Code(err) == codes.DeadlineExceeded; first || !cut {
			missing, unread = notListening(job.baked, open), err
		}
		if unread == nil && len(missing) == 0 {
			return
		}
		resp, err := runtime.InspectMachine(bound, &v1alpha2.InspectMachineRequest{MachineId: id})
		if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND || err == nil && resp.GetMachine().GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
			return
		}
		select {
		case <-bound.Done():
			switch {
			case ctx.Err() != nil:
			case unread != nil:
				t.log.Warn("a template snapshot is taken without knowing whether its plugins' services listen: the guest's socket tables could not be read", "template", job.template, "machine", id, "waited", t.servicesTimeout, "error", unread)
			default:
				t.log.Warn("a template snapshot is taken before its plugins' services listen", "template", job.template, "machine", id, "missing", missing, "waited", t.servicesTimeout)
			}
			return
		case <-time.After(t.interval / 2):
		}
	}
}

// notListening names each address the plugins of baked declare that open does
// not hold, after its plugin's name.
func notListening(baked []readyPlugin, open map[string]bool) []string {
	var missing []string
	for _, r := range baked {
		for _, address := range r.pulled.config.Listens {
			if !open[address] {
				missing = append(missing, r.want.Name+" "+address)
			}
		}
	}
	return missing
}

// listening answers the addresses the machine's guest listens on, in the form
// of plugin.Config.Listens. It reads the kernel's tables rather than
// connecting, so no service sees a client before the snapshot. A table the
// guest's kernel lacks holds nothing.
func listening(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, id string) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, guestTablesTimeout)
	defer cancel()
	open := map[string]bool{}
	for _, table := range []string{guestTCP, guestTCP6, guestUnix} {
		raw, err := readGuestFile(ctx, runtime, id, table, maxGuestTable)
		if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
			continue
		}
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(raw) {
			f := strings.Fields(line)
			switch {
			case table == guestUnix && len(f) >= 8 && f[3] == unixListening:
				open["unix:"+f[7]] = true
			case table != guestUnix && len(f) >= 4 && f[3] == tcpListen:
				_, hex, _ := strings.Cut(f[1], ":")
				if port, err := strconv.ParseUint(hex, 16, 16); err == nil {
					open[fmt.Sprintf("tcp:%d", port)] = true
				}
			}
		}
	}
	return open, nil
}

// readGuestFile reads a file of the machine's own root whole, and fails on one
// of more than limit bytes. The caller ends ctx, which ends a read cut short.
func readGuestFile(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, id, path string, limit int) (string, error) {
	stream, err := runtime.ReadFile(ctx, &v1alpha2.ReadFileRequest{MachineId: id, Path: path})
	if err != nil {
		return "", runtimeError("read "+path+" of machine "+id, err)
	}
	var b strings.Builder
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return b.String(), nil
		}
		if err != nil {
			return "", runtimeError("read "+path+" of machine "+id, err)
		}
		if b.Len()+len(resp.GetChunk()) > limit {
			return "", fmt.Errorf("read %s of machine %s: it holds more than %d bytes", path, id, limit)
		}
		b.Write(resp.GetChunk())
	}
}
