package command

import (
	"context"
	"io"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/garamsh/mvmd/mvmctl/internal/cluster"
)

// clusterTimeout bounds a cluster command's reads of the API server.
const clusterTimeout = time.Minute

const upgradeCheckLong = "upgrade-check reads the cluster the kubeconfig names: mvmd's CRDs by their app.kubernetes.io/version label, mvm-controller by the mvmd.garam.sh/controller-release annotation it writes on its RuntimeClasses, the gateway's DaemonSet by its label, each node agent by its Pod's label and each node's shim by its mvmd.garam.sh/ReleaseWindow condition (ADR 0188 item 8). It prints the upgrade's steps in the order ADR 0120 item 6 sets, the CRDs, then the controller and webhook, then the gateway, then each node, with the release each runs now, and marks a Talos node, whose upgrade reboots it, to be suspended first. It exits 1 where a later step runs a newer release than an earlier one, a node agent is more than one minor behind the target, a node is outside its window, a release cannot be read, or the target is older than the CRDs. It replaces nothing."

// clusterCommands is cluster: reading and preparing a Kubernetes cluster that runs mvmd's chart.
func clusterCommands() *cobra.Command {
	return parent("cluster", "check an upgrade of mvmd on a Kubernetes cluster",
		described(leaf("upgrade-check", "print an upgrade's steps in order and refuse one out of order or outside the window", upgradeCheck), upgradeCheckLong, "mvmctl cluster upgrade-check --to v0.2.0"),
	)
}

// kubeFlags are the flags of a command that reads the cluster.
type kubeFlags struct{ kubeconfig, context *string }

func newKubeFlags(fs *pflag.FlagSet) kubeFlags {
	return kubeFlags{
		kubeconfig: fs.String("kubeconfig", "", "the kubeconfig of the cluster; empty is $KUBECONFIG, else ~/.kube/config"),
		context:    fs.String("context", "", "the kubeconfig's context; empty is its current one"),
	}
}

func upgradeCheck(fs *pflag.FlagSet) runner {
	kube := newKubeFlags(fs)
	to := fs.String("to", "", "the release the cluster is upgraded to, such as v0.2.0")
	return func(args []string, stdout, _ io.Writer) error {
		if err := positional(args, 0); err != nil {
			return err
		}
		if err := require(fs, "to"); err != nil {
			return err
		}
		cs, dyn, err := cluster.Connect(*kube.kubeconfig, *kube.context)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), clusterTimeout)
		defer cancel()
		state, err := cluster.Read(ctx, cs, dyn)
		if err != nil {
			return err
		}
		plan, err := cluster.NewPlan(state, *to)
		if err != nil {
			return err
		}
		return plan.Print(stdout)
	}
}
