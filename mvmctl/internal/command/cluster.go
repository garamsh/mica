package command

import (
	"context"
	"io"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/garamsh/mvmd/lib/release"
	"github.com/garamsh/mvmd/mvmctl/internal/cluster"
)

// clusterTimeout bounds a cluster command's reads of the API server.
const clusterTimeout = time.Minute

const upgradeCheckLong = "upgrade-check reads the cluster the kubeconfig names: mvmd's CRDs by their app.kubernetes.io/version label, mvm-controller by the mvmd.garam.sh/controller-release annotation it writes on its RuntimeClasses, the gateway's DaemonSet by its label, each node agent by its Pod's label and each node's shim by its mvmd.garam.sh/ReleaseWindow condition (ADR 0188 item 8). It prints the upgrade's steps in the order ADR 0120 item 6 sets, the CRDs, then the controller and webhook, then the gateway, then each node, with the release each runs now, and marks a Talos node, whose upgrade reboots it, to be suspended first. It exits 1 where a later step runs a newer release than an earlier one, a node agent is more than one minor behind the target, a node is outside its window, a release cannot be read, or the target is older than the CRDs. It warns, and exits as it would without the warning, of each node where the target release ships another version of a handler's VMM than the node's mvmd.garam.sh/vmms annotation names, since no VM saved before is restored after, and names the Suspended Sandboxes, the VMs asleep on disk and the SandboxSnapshots saved there; where it cannot tell, it says so and why (ADR 0211). It knows only the VMMs of its own release: run the mvmctl of the target. It replaces nothing."

const suspendNodeLong = "suspend-node cordons the node, recording on it that it did, and makes each running Sandbox whose Pod of an mvmd RuntimeClass runs there Suspended, marked mvmd.garam.sh/suspended-for-node, so its VM is written to the node's disk and its Pod ends (ADR 0187, ADR 0188 item 9). It waits until each such Pod is gone and its Sandbox names its snapshot, and exits 1 naming each Sandbox that did not get there within --timeout, with its last SuspendSnapshotFailed event. Before it suspends any, it gives upgrade-check's warning of VMs an upgrade of the node to this mvmctl's release would not restore, and names each Sandbox whose VM runs in a VMM its node has replaced, which is not restored once suspended (ADR 0211). A Sandbox already Suspended is left as it is. It reboots nothing: reboot or upgrade the node with your own tool, then run resume-node."

const resumeNodeLong = "resume-node sets each Sandbox suspend-node marked for the node Running again and uncordons the node if suspend-node cordoned it; a node that was cordoned before stays cordoned, and no Pod is scheduled on it until you uncordon it. Each Sandbox's next Pod is pinned to the node, where its VM is restored from the snapshot (ADR 0187, ADR 0188 item 9). It waits until each Sandbox's Pod runs, then removes the mark, and exits 1 naming each Sandbox whose Pod does not run within --timeout, with the Pod's last Warning event (ADR 0210). Run it again to wait again."

// clusterCommands is cluster: reading and preparing a Kubernetes cluster that runs mvmd's chart.
func clusterCommands() *cobra.Command {
	return parent("cluster", "check an upgrade of mvmd on a Kubernetes cluster and suspend a node's workspaces across its reboot",
		described(leaf("upgrade-check", "print an upgrade's steps in order and refuse one out of order or outside the window", upgradeCheck), upgradeCheckLong, "mvmctl cluster upgrade-check --to v0.2.0"),
		described(leaf("suspend-node <node>", "cordon a node and suspend its running Sandboxes, keeping their VMs on its disk, before it reboots", suspendNode), suspendNodeLong, "mvmctl cluster suspend-node worker-1"),
		described(leaf("resume-node <node>", "set the Sandboxes suspend-node suspended Running again, uncordon the node it cordoned and wait until they run", resumeNode), resumeNodeLong, "mvmctl cluster resume-node worker-1"),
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
		plan, err := cluster.NewPlan(state, cluster.ShippedBy(*to))
		if err != nil {
			return err
		}
		return plan.Print(stdout)
	}
}

// nodeTimeout is how long suspend-node waits by default for the node's Sandboxes to be kept, and
// resume-node for them to run.
const nodeTimeout = 10 * time.Minute

func suspendNode(fs *pflag.FlagSet) runner {
	kube := newKubeFlags(fs)
	timeout := fs.Duration("timeout", nodeTimeout, "how long to wait for each Sandbox's Pod to end and its snapshot to be named")
	return func(args []string, stdout, _ io.Writer) error {
		if err := positional(args, 1); err != nil {
			return err
		}
		s, err := newSuspend(kube, stdout)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), *timeout+clusterTimeout)
		defer cancel()
		return s.SuspendNode(ctx, args[0], *timeout)
	}
}

func resumeNode(fs *pflag.FlagSet) runner {
	kube := newKubeFlags(fs)
	timeout := fs.Duration("timeout", nodeTimeout, "how long to wait for each Sandbox's Pod to run")
	return func(args []string, stdout, _ io.Writer) error {
		if err := positional(args, 1); err != nil {
			return err
		}
		s, err := newSuspend(kube, stdout)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), *timeout+clusterTimeout)
		defer cancel()
		return s.ResumeNode(ctx, args[0], *timeout)
	}
}

func newSuspend(kube kubeFlags, stdout io.Writer) (cluster.Suspend, error) {
	cs, dyn, err := cluster.Connect(*kube.kubeconfig, *kube.context)
	if err != nil {
		return cluster.Suspend{}, err
	}
	return cluster.Suspend{Kube: cs, Dynamic: dyn, Out: stdout, Poll: 2 * time.Second, Shipped: cluster.ShippedBy(release.Version())}, nil
}
