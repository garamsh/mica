package convertchannel_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/daemon/internal/convertapi/v1alpha1"
	"github.com/garamsh/mica/daemon/internal/convertchannel"
	"github.com/garamsh/mica/daemon/internal/image"
	"github.com/garamsh/mica/daemon/internal/machine"
)

const (
	tarType = "application/vnd.oci.image.layer.v1.tar"
	gzType  = "application/vnd.oci.image.layer.v1.tar+gzip"
)

// fakeConverter is a converter whose answer a test chooses. It keeps the
// requests of the call it served.
type fakeConverter struct {
	convertv1alpha1.UnimplementedConvertServiceServer
	answer func(stream grpc.ClientStreamingServer[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse]) error

	mu   sync.Mutex
	seen []*convertv1alpha1.ConvertRequest
}

// readAll reads the stream to its end and answers with the length.
func (f *fakeConverter) readAll(length uint64) func(grpc.ClientStreamingServer[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse]) error {
	return func(stream grpc.ClientStreamingServer[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse]) error {
		for {
			msg, err := stream.Recv()
			if err != nil {
				break
			}
			f.mu.Lock()
			f.seen = append(f.seen, msg)
			f.mu.Unlock()
		}
		return stream.SendAndClose(&convertv1alpha1.ConvertResponse{Result: &convertv1alpha1.ConvertResponse_Converted{Converted: &convertv1alpha1.Converted{Length: length}}})
	}
}

func (f *fakeConverter) Convert(stream grpc.ClientStreamingServer[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse]) error {
	return f.answer(stream)
}

// dialer is a Connector to a server on a Unix socket, which records the VM and
// the port it was asked for.
type dialer struct {
	path string
	mu   sync.Mutex
	ids  []machine.MachineID
	port []uint32
}

func (d *dialer) GuestConn(ctx context.Context, id machine.MachineID, port uint32) (net.Conn, error) {
	d.mu.Lock()
	d.ids = append(d.ids, id)
	d.port = append(d.port, port)
	d.mu.Unlock()
	var nd net.Dialer
	return nd.DialContext(ctx, "unix", d.path)
}

// serve starts the fake on a socket and returns the adapter over it.
func serve(t *testing.T, f *fakeConverter) (*convertchannel.Converter, *dialer) {
	t.Helper()
	dir, err := os.MkdirTemp("", "conv")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "c.sock")
	lis, err := net.Listen("unix", path)
	require.NoError(t, err)
	srv := grpc.NewServer()
	convertv1alpha1.RegisterConvertServiceServer(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	d := &dialer{path: path}
	return convertchannel.New(d), d
}

// layerFile writes a staged layer of the given content and returns it.
func layerFile(t *testing.T, mediaType string, content []byte) image.StagedLayer {
	t.Helper()
	path := filepath.Join(t.TempDir(), "layer")
	require.NoError(t, os.WriteFile(path, content, 0o600))
	return image.StagedLayer{Path: path, MediaType: mediaType}
}

func jobOf(layers ...image.StagedLayer) image.ConversionJob {
	return image.ConversionJob{FilesystemUUID: "11111111-2222-3333-4444-555555555555", Layers: layers, NameSetBytes: 4096}
}

func TestConvert_StreamsTheStartThenEachLayerInTwoPasses(t *testing.T) {
	f := &fakeConverter{}
	f.answer = f.readAll(777)
	c, d := serve(t, f)
	big := bytes.Repeat([]byte("x"), 2<<20+5) // more than two Data messages
	first := layerFile(t, tarType, []byte("first"))
	second := layerFile(t, gzType, big)

	length, err := c.Convert(context.Background(), "convert-abc", jobOf(first, second))
	require.NoError(t, err)
	assert.Equal(t, uint64(777), length)

	// It reached the VM it was asked for, on the converter's port.
	assert.Equal(t, []machine.MachineID{"convert-abc"}, d.ids)
	assert.Equal(t, []uint32{1025}, d.port)

	// The first message is the Start, with the job's fields in manifest order.
	require.NotEmpty(t, f.seen)
	start := f.seen[0].GetStart()
	require.NotNil(t, start, "the first message is a Start")
	assert.Equal(t, "11111111-2222-3333-4444-555555555555", start.GetFilesystemUuid())
	assert.Equal(t, []string{tarType, gzType}, start.GetLayerMediaTypes())
	assert.Equal(t, uint64(4096), start.GetNameSetLimitBytes())

	// Then each layer's names pass and content pass, each with the layer's
	// bytes whole, in Data messages of at most 1 MiB.
	type passed struct {
		layer uint32
		kind  convertv1alpha1.PassKind
		data  []byte
	}
	var passes []*passed
	for _, m := range f.seen[1:] {
		switch p := m.GetMessage().(type) {
		case *convertv1alpha1.ConvertRequest_Pass:
			passes = append(passes, &passed{layer: p.Pass.GetLayer(), kind: p.Pass.GetKind()})
		case *convertv1alpha1.ConvertRequest_Data:
			require.NotEmpty(t, passes, "Data before any Pass")
			assert.LessOrEqual(t, len(p.Data), 1<<20)
			last := passes[len(passes)-1]
			last.data = append(last.data, p.Data...)
		default:
			t.Fatalf("unexpected message %v", m)
		}
	}
	require.Len(t, passes, 4)
	names, content := convertv1alpha1.PassKind_PASS_KIND_NAMES, convertv1alpha1.PassKind_PASS_KIND_CONTENT
	want := []struct {
		layer uint32
		kind  convertv1alpha1.PassKind
		data  []byte
	}{{0, names, []byte("first")}, {0, content, []byte("first")}, {1, names, big}, {1, content, big}}
	for i, w := range want {
		assert.Equal(t, w.layer, passes[i].layer, "pass %d", i)
		assert.Equal(t, w.kind, passes[i].kind, "pass %d", i)
		assert.True(t, bytes.Equal(w.data, passes[i].data), "pass %d carries the layer's bytes", i)
	}
}

func fail(step convertv1alpha1.FailureStep, message string) func(grpc.ClientStreamingServer[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse]) error {
	return func(stream grpc.ClientStreamingServer[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse]) error {
		for {
			if _, err := stream.Recv(); err != nil {
				break
			}
		}
		return stream.SendAndClose(&convertv1alpha1.ConvertResponse{Result: &convertv1alpha1.ConvertResponse_Failure{Failure: &convertv1alpha1.Failure{Step: step, Message: message}}})
	}
}

// Each failure step the contract names has a row; the message each carries is
// the text of another step, so a mapping that read it would be wrong.
func TestConvert_AFailureMapsByItsStepAndNotByItsMessage(t *testing.T) {
	rows := []struct {
		step convertv1alpha1.FailureStep
		want image.ConversionStep
	}{
		{convertv1alpha1.FailureStep_FAILURE_STEP_START, image.StepStart},
		{convertv1alpha1.FailureStep_FAILURE_STEP_LAYER_TYPE, image.StepLayerType},
		{convertv1alpha1.FailureStep_FAILURE_STEP_STREAM, image.StepStreamOrder},
		{convertv1alpha1.FailureStep_FAILURE_STEP_NAMES, image.StepNames},
		{convertv1alpha1.FailureStep_FAILURE_STEP_NAME_LIMIT, image.StepNameLimit},
		{convertv1alpha1.FailureStep_FAILURE_STEP_CONVERT, image.StepConvert},
		{convertv1alpha1.FailureStep_FAILURE_STEP_OUTPUT, image.StepOutput},
	}
	for _, r := range rows {
		t.Run(string(r.want), func(t *testing.T) {
			f := &fakeConverter{answer: fail(r.step, "the output step failed")}
			c, _ := serve(t, f)
			_, err := c.Convert(context.Background(), "m", jobOf(layerFile(t, tarType, []byte("a"))))
			var failure *image.ConversionFailure
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, r.want, failure.Step)
			assert.Equal(t, "the output step failed", failure.Message)
			assert.NotErrorIs(t, err, machine.ErrGuestUnreachable)
		})
	}

	// Controls: a value the daemon has no step for is an opaque error, not a
	// step of the port.
	for name, step := range map[string]convertv1alpha1.FailureStep{
		"unspecified": convertv1alpha1.FailureStep_FAILURE_STEP_UNSPECIFIED,
		"unknown":     convertv1alpha1.FailureStep(99),
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeConverter{answer: fail(step, "the output step failed")}
			c, _ := serve(t, f)
			_, err := c.Convert(context.Background(), "m", jobOf(layerFile(t, tarType, []byte("a"))))
			require.Error(t, err)
			var failure *image.ConversionFailure
			assert.False(t, errors.As(err, &failure))
			assert.NotErrorIs(t, err, machine.ErrGuestUnreachable)
		})
	}

	// Control: an answer with a length is no error.
	f := &fakeConverter{}
	f.answer = f.readAll(1)
	c, _ := serve(t, f)
	_, err := c.Convert(context.Background(), "m", jobOf(layerFile(t, tarType, []byte("a"))))
	require.NoError(t, err)
}

// A converter that has failed answers before it has read every layer; the
// client is still sending, and what it reports is the failure.
func TestConvert_AFailureAnsweredEarlyIsReportedWhileTheClientStillSends(t *testing.T) {
	f := &fakeConverter{answer: func(stream grpc.ClientStreamingServer[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse]) error {
		_, _ = stream.Recv() // the Start only
		return stream.SendAndClose(&convertv1alpha1.ConvertResponse{Result: &convertv1alpha1.ConvertResponse_Failure{Failure: &convertv1alpha1.Failure{Step: convertv1alpha1.FailureStep_FAILURE_STEP_LAYER_TYPE, Message: "refused"}}})
	}}
	c, _ := serve(t, f)
	big := layerFile(t, tarType, bytes.Repeat([]byte("x"), 32<<20))

	_, err := c.Convert(context.Background(), "m", jobOf(big))
	var failure *image.ConversionFailure
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, image.StepLayerType, failure.Step)
}

func TestConvert_AStatusMapsByItsCodeAndNotByItsMessage(t *testing.T) {
	rows := []struct {
		name    string
		code    codes.Code
		message string
		check   func(t *testing.T, err error)
	}{
		{"unavailable is an unreachable converter", codes.Unavailable, "gone", func(t *testing.T, err error) {
			assert.ErrorIs(t, err, machine.ErrGuestUnreachable)
		}},
		{"deadline exceeded", codes.DeadlineExceeded, "slow", func(t *testing.T, err error) {
			assert.ErrorIs(t, err, context.DeadlineExceeded)
		}},
		{"already exists is a second call", codes.AlreadyExists, "x", func(t *testing.T, err error) {
			assert.ErrorContains(t, err, "already served a conversion")
			assert.NotErrorIs(t, err, machine.ErrGuestUnreachable)
		}},
		// Control: a code with no row, whose message says what another row's
		// code would, is neither unreachable nor a served conversion.
		{"internal with another code's words", codes.Internal, "unavailable: already exists", func(t *testing.T, err error) {
			require.Error(t, err)
			assert.NotErrorIs(t, err, machine.ErrGuestUnreachable)
			assert.NotContains(t, err.Error(), "already served a conversion")
			assert.ErrorContains(t, err, "Internal")
		}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			f := &fakeConverter{answer: func(grpc.ClientStreamingServer[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse]) error {
				return status.Error(r.code, r.message)
			}}
			c, _ := serve(t, f)
			_, err := c.Convert(context.Background(), "m", jobOf(layerFile(t, tarType, []byte("a"))))
			require.Error(t, err)
			r.check(t, err)
		})
	}
}

func TestConvert_ACanceledContextIsCanceled(t *testing.T) {
	started := make(chan struct{})
	f := &fakeConverter{answer: func(stream grpc.ClientStreamingServer[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse]) error {
		close(started)
		<-stream.Context().Done()
		return stream.Context().Err()
	}}
	c, _ := serve(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()

	_, err := c.Convert(ctx, "m", jobOf(layerFile(t, tarType, []byte("a"))))
	require.ErrorIs(t, err, context.Canceled)
}

// lateConnector refuses its first dials as a guest that is not listening yet
// does, and then connects through the dialer. It counts the dials.
type lateConnector struct {
	to      *dialer
	refused int

	mu    sync.Mutex
	dials int
}

func (c *lateConnector) GuestConn(ctx context.Context, id machine.MachineID, port uint32) (net.Conn, error) {
	c.mu.Lock()
	c.dials++
	n := c.dials
	c.mu.Unlock()
	if n <= c.refused {
		return nil, errors.Join(machine.ErrGuestUnreachable, io.EOF)
	}
	return c.to.GuestConn(ctx, id, port)
}

func (c *lateConnector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dials
}

// A converter that starts listening after the first dials were refused is
// reached, and the control, a converter that never listens, ends at the
// context's end as an unreachable one.
func TestConvert_WaitsForAConverterThatListensAfterTheFirstDials(t *testing.T) {
	const refused = 3
	f := &fakeConverter{}
	f.answer = f.readAll(55)
	_, d := serve(t, f)
	late := &lateConnector{to: d, refused: refused}
	c := convertchannel.New(late)

	length, err := c.Convert(context.Background(), "m", jobOf(layerFile(t, tarType, []byte("a"))))
	require.NoError(t, err)
	assert.Equal(t, uint64(55), length)
	// The setup did refuse the first dials, and the conversion went through
	// the one after them.
	assert.Equal(t, refused+1, late.count())

	never := &lateConnector{to: d, refused: 1 << 30}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	_, err = convertchannel.New(never).Convert(ctx, "m", jobOf(layerFile(t, tarType, []byte("a"))))
	require.ErrorIs(t, err, machine.ErrGuestUnreachable)
	assert.ErrorContains(t, err, "did not listen before the conversion's time ended")
	assert.Greater(t, never.count(), 1, "it tried again before the context ended")
}

// A context canceled while the converter is not listening ends the wait as a
// cancellation and not as an unreachable converter.
func TestConvert_ACanceledWaitIsCanceled(t *testing.T) {
	never := &lateConnector{refused: 1 << 30}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel)

	_, err := convertchannel.New(never).Convert(ctx, "m", jobOf(layerFile(t, tarType, []byte("a"))))
	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, machine.ErrGuestUnreachable)
}

func TestConvert_AMissingLayerFileIsAReadFailureAndNotAStatus(t *testing.T) {
	f := &fakeConverter{}
	f.answer = f.readAll(1)
	c, _ := serve(t, f)
	gone := image.StagedLayer{Path: filepath.Join(t.TempDir(), "absent"), MediaType: tarType}

	_, err := c.Convert(context.Background(), "m", jobOf(gone))
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.NotErrorIs(t, err, machine.ErrGuestUnreachable)
	var failure *image.ConversionFailure
	assert.False(t, errors.As(err, &failure))
}

// vmmEndedConnector always returns ErrVMMEnded, as a connector whose VMM
// has ended does. It counts the dials to prove the converter fails at once
// and does not wait for backoff.
type vmmEndedConnector struct {
	mu    sync.Mutex
	dials int
}

func (c *vmmEndedConnector) GuestConn(ctx context.Context, id machine.MachineID, port uint32) (net.Conn, error) {
	c.mu.Lock()
	c.dials++
	c.mu.Unlock()
	return nil, machine.ErrVMMEnded
}

func (c *vmmEndedConnector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dials
}

// vmmEndedUnreachableConnector returns ErrGuestUnreachable for the first n
// dials, then connects through the dialer. It is a control that isolates
// ErrVMMEnded from generic connection refusal.
type vmmEndedUnreachableConnector struct {
	to      *dialer
	refused int
	mu      sync.Mutex
	dials   int
}

func (c *vmmEndedUnreachableConnector) GuestConn(ctx context.Context, id machine.MachineID, port uint32) (net.Conn, error) {
	c.mu.Lock()
	c.dials++
	n := c.dials
	c.mu.Unlock()
	if n <= c.refused {
		return nil, errors.Join(machine.ErrGuestUnreachable, io.EOF)
	}
	return c.to.GuestConn(ctx, id, port)
}

func (c *vmmEndedUnreachableConnector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dials
}

// A conversion whose connector returns ErrVMMEnded fails at once, without
// waiting for the backoff that the converter normally uses when the
// converter has not yet started. The error names the ended VMM.
func TestConvert_FailsAtOnceWhenTheConnectorReturnsErrVMMEnded(t *testing.T) {
	f := &fakeConverter{}
	f.answer = f.readAll(99)
	_, d := serve(t, f)
	v := &vmmEndedConnector{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()

	_, err := convertchannel.New(v).Convert(ctx, "m", jobOf(layerFile(t, tarType, []byte("a"))))
	require.ErrorIs(t, err, machine.ErrVMMEnded)
	assert.ErrorContains(t, err, "the converter VMM has ended")
	// The connector was called only once: no backoff wait.
	assert.Equal(t, 1, v.count())
	// It returned well before the conversion limit.
	assert.Less(t, time.Since(start), 200*time.Millisecond)

	// Control: a connector that answers ErrGuestUnreachable alone for its
	// first dials and then connects is waited for and succeeds, with a dial
	// count above 1. This isolates ErrVMMEnded from generic connection refusal.
	u := &vmmEndedUnreachableConnector{to: d, refused: 3}
	length, err := convertchannel.New(u).Convert(context.Background(), "m", jobOf(layerFile(t, tarType, []byte("a"))))
	require.NoError(t, err)
	assert.Equal(t, uint64(99), length)
	assert.Greater(t, u.count(), 1, "it retried before connecting")
}
