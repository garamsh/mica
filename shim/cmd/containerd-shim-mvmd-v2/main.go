// Command containerd-shim-mvmd-v2 is mvmd's containerd shim v2, the runtime
// type io.containerd.mvmd.v2 of the RuntimeClasses mvmd-light and
// mvmd-computer: containerd's shim library runs it, and each Task API call it
// serves goes to the node agent on the same node (ADR 0126, ADR 0154).
package main

import (
	"context"

	"github.com/containerd/containerd/v2/pkg/shim"

	"github.com/garamsh/mvmd/shim/internal/manager"
	"github.com/garamsh/mvmd/shim/internal/task"
)

func main() {
	task.Register(manager.Version())
	shim.Run(context.Background(), manager.Manager{})
}
