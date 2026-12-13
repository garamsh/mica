package proxy

import (
	"context"
	"time"
)

// watch calls load every interval until ctx ends, and passes kept each failure once while load
// keeps failing the same way.
func watch(ctx context.Context, every time.Duration, load func() error, kept func(error)) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	var last string
	for {
		if err := load(); err != nil {
			if msg := err.Error(); msg != last {
				kept(err)
				last = msg
			}
		} else {
			last = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
