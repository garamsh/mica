package command

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

// Run runs mvmctl with args, the command line without the program's name.
func Run(args []string, stdout, stderr io.Writer) error {
	root := newRoot()
	root.SetArgs(append([]string{}, args...))
	root.SetOut(stdout)
	root.SetErr(stderr)
	return root.Execute()
}

// newRoot is the tree of mvmctl's commands. Every command is built afresh, so the values its flags
// hold are those of one run.
func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "mvmctl",
		Short:         "the operator's tool for mvmd's hosts and workspace plugins",
		Long:          "mvmctl writes mvmd's configuration on a packaged host, checks a host, upgrades a cluster and builds and pushes workspace plugins.",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.ArbitraryArgs,
	}
	root.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		return fmt.Errorf("%w (see: %s -h)", err, c.CommandPath())
	})
	root.RunE = func(c *cobra.Command, args []string) error {
		if len(args) > 0 {
			return fmt.Errorf("unknown command %q", args[0])
		}
		_ = c.Help()
		return fmt.Errorf("a command is required")
	}
	root.AddCommand(
		genCommands(),
		hostCommands(),
		clusterCommands(),
		parent("plugin", "build a workspace plugin from a devcontainer Feature and push it to a registry",
			described(leaf("build <feature>", "build a plugin on each base image into an OCI image layout", pluginBuild), pluginBuildLong, ""),
			described(leaf("push <layout> <repository>", "push a layout's plugins to a registry, signed with --sign-key", pluginPush), pluginPushLong, "")),
	)
	return root
}

// hostCommands is host: the check of the host mvmctl runs on, the image cache of a packaged host and
// the installer's seed.
func hostCommands() *cobra.Command {
	return parent("host", "check the host this runs on, put its image cache in place, and write an installer's seed",
		described(leaf("check", "check that the host this runs on meets the conditions naru runs under", hostCheck),
			"check reads the host it runs on: the kernel release, Landlock, cgroup v2 and its controllers, nf_tables, IPv4 forwarding, KVM, tun, WireGuard and the file system of mvmd's image cache (naru ADR 0143, ADR 0087). It prints one line per condition, ok or missing with what meets it, and exits 1 when one is missing. It needs no client file.", ""),
		described(leaf("image-cache", "put mvmd's image cache on an ext4 with fs-verity in a file, where the host's file system has none", hostImageCache),
			"image-cache runs on the host, as root. Where the file system of /var/lib/mvmd/images takes no fs-verity, such as a desktop's ext4, it makes /var/lib/mvmd/images.ext4, a sparse ext4 with the verity feature, and starts var-lib-mvmd-images.mount, which the mvmd package ships and which mounts it there at every boot before mvmd starts (ADR 0087). Where the file exists it only starts the unit, and where the cache's file system takes fs-verity it does nothing, so it is safe to run again. It refuses to mount over an image cache that holds entries.", ""),
		leaf("install-seed", "write the NoCloud drive a new host boots the installer with (offline)", hostInstallSeed),
	)
}

// genCommands is gen: what writes files, offline.
func genCommands() *cobra.Command {
	return parent("gen", "write a package host's configuration",
		leaf("mvmd-config", "render mvmd's configuration on a packaged host from a template and the guest manifest", genMvmdConfig),
	)
}
