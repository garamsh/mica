package node

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// PullEvents records what the node agent says of a Pod's image pull.
type PullEvents interface {
	// RecordPodEvent records an event on the Pod of namespace, name and uid, a
	// warning when warning is set.
	RecordPodEvent(ctx context.Context, namespace, name, uid, reason, message string, warning bool) error
}

// SetPullEvents sets where a running pull is reported; with none, nowhere.
func (s *Shim) SetPullEvents(events PullEvents) { s.pullEvents = events }

// reasonPullingImage is the reason of the events on a Pod whose image is being
// pulled.
const reasonPullingImage = "PullingImage"

// A pull is reported once it has run defaultPullReportAfter, so one that ends
// at once says nothing, and then every defaultPullReportEvery.
const (
	defaultPullReportAfter = 5 * time.Second
	defaultPullReportEvery = 30 * time.Second
)

// pullProgressRelease is the release of the runtime API that added Get image
// pull (RA-203).
const pullProgressRelease = 19

// pullEventTimeout bounds the recording of the event of a pull an attempt gave
// up on, whose own context has ended.
const pullEventTimeout = 5 * time.Second

// reportPull records events on the Pod p while the pull of ref runs, until the
// function it returns is called.
func (s *Shim) reportPull(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, p pod, ref *v1alpha2.ImageRef) (stop func()) {
	if s.pullEvents == nil || p.Namespace == "" || p.Name == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(s.pullReportAfter)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			s.pullEvent(ctx, p, pullMessage(ctx, runtime, ref), false)
			timer.Reset(s.pullReportEvery)
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// pullMessage says which image is being pulled and, where the handler's micad
// tells, how far the pull is.
func pullMessage(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, ref *v1alpha2.ImageRef) string {
	message := "pulling image " + ref.GetRepository() + "@" + ref.GetDigest()
	info, err := runtime.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	if err != nil || info.GetRelease() < pullProgressRelease {
		return message
	}
	resp, err := runtime.GetImagePull(ctx, &v1alpha2.GetImagePullRequest{Digest: ref.GetDigest()})
	if err != nil || resp.GetPull() == nil {
		return message
	}
	read, total := resp.GetPull().GetLayerBytesRead(), resp.GetPull().GetLayerBytesTotal()
	switch {
	case total == 0:
		return message + ": reading its manifest"
	case read >= total:
		return message + ": every layer read, converting the image"
	}
	return fmt.Sprintf("%s: %d of %d MiB of its layers read", message, read>>20, total>>20)
}

// gaveUp is the error of an attempt that ended while its pull of ref ran,
// which it also records on the Pod: the runtime runs a pull to its end whether
// or not its caller waits, and a later attempt joins it.
func (s *Shim) gaveUp(ctx context.Context, p pod, ref *v1alpha2.ImageRef) error {
	message := "this attempt gave up on the pull of image " + ref.GetRepository() + "@" + ref.GetDigest() +
		", which goes on on the node; a later attempt joins it"
	if s.pullEvents != nil && p.Namespace != "" && p.Name != "" {
		recording, cancel := context.WithTimeout(context.WithoutCancel(ctx), pullEventTimeout)
		defer cancel()
		s.pullEvent(recording, p, message, true)
	}
	return status.Error(status.FromContextError(ctx.Err()).Code(), message)
}

func (s *Shim) pullEvent(ctx context.Context, p pod, message string, warning bool) {
	if err := s.pullEvents.RecordPodEvent(ctx, p.Namespace, p.Name, p.UID, reasonPullingImage, message, warning); err != nil && ctx.Err() == nil {
		s.log.Warn("record an event on the Pod", "namespace", p.Namespace, "pod", p.Name, "reason", reasonPullingImage, "error", err)
	}
}
