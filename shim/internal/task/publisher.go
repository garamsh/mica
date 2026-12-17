package task

import (
	"context"

	"github.com/containerd/containerd/v2/core/events"
)

// Publisher sends containerd the task events the service raises: containerd's
// shim library gives one that forwards them to containerd's event service.
type Publisher interface {
	Publish(ctx context.Context, topic string, event events.Event) error
}
