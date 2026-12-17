package forward

import (
	"context"

	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// Exec forwards the registration of a process in a container; Start runs it.
func (f *Forwarder) Exec(ctx context.Context, p ExecProcess) error {
	_, err := f.api.Exec(ctx, &v1alpha1.ExecRequest{
		ContainerId: p.ContainerID,
		ExecId:      p.ExecID,
		Process:     p.Spec,
		Stdio:       toStdio(p.Stdio),
	})
	return translate("exec", err)
}
