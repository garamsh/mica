// Command containerd-shim-mica-v2 is MICA's containerd shim v2, the runtime
// type io.containerd.mica.v2 of the RuntimeClasses mica-light and
// mica-computer: containerd's shim library runs it, and each Task API call it
// serves goes to the node agent on the same node (ADR 0126, ADR 0154).
package main

import (
	"context"

	"github.com/containerd/containerd/v2/pkg/shim"

	"github.com/garamsh/mica/shim/internal/manager"
	"github.com/garamsh/mica/shim/internal/task"
)

func main() {
	task.Register(manager.Version())
	shim.Run(context.Background(), manager.Manager{})
}
