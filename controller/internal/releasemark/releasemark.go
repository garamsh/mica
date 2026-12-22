// Package releasemark writes the release mica-controller was built for on each
// of its RuntimeClasses, where every node agent reads it to check that it is
// within the controller's release window (ADR 0188).
package releasemark

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/garamsh/mica/lib/release"
)

// Annotation is the RuntimeClass annotation that holds the controller's
// release.
const Annotation = release.AnnotationControllerRelease

// Mark writes rel on each RuntimeClass of classes, taking the annotation
// off when rel is empty, a build that was not stamped, so no node agent
// checks against an earlier controller's. A RuntimeClass not there is left.
func Mark(ctx context.Context, c client.Client, classes []string, rel string) error {
	var value any
	if rel != "" {
		value = rel
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{Annotation: value}}})
	if err != nil {
		return err
	}
	for _, name := range classes {
		rc := &nodev1.RuntimeClass{}
		rc.Name = name
		err := c.Patch(ctx, rc, client.RawPatch(types.MergePatchType, patch))
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("write the controller's release on RuntimeClass %s: %w", name, err)
		}
	}
	return nil
}

// Runnable marks the RuntimeClasses at start, trying again every retry until
// it succeeds, then waits for ctx to end.
func Runnable(c client.Client, classes []string, rel string, retry time.Duration, log *slog.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		for {
			err := Mark(ctx, c, classes, rel)
			if err == nil {
				log.Info("wrote the controller's release on its RuntimeClasses", "release", rel, "runtime_classes", classes)
				break
			}
			log.Warn("write the controller's release on its RuntimeClasses", "error", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(retry):
			}
		}
		<-ctx.Done()
		return nil
	}
}
