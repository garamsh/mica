package command

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

// Run runs mica with args, the command line without the program's name.
func Run(args []string, stdout, stderr io.Writer) error {
	root := newRoot()
	root.SetArgs(append([]string{}, args...))
	root.SetOut(stdout)
	root.SetErr(stderr)
	return root.Execute()
}

// newRoot is the tree of mica's commands. Every command is built afresh, so the values its flags
// hold are those of one run.
func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "mica",
		Short:         "the operator's command of MICA, for its hosts, clusters and plugins",
		Long:          "MICA (Modular Isolated Computer Architecture) runs isolated computers, each a virtual machine made from a container image. mica is its operator's command: it checks a host and writes the configuration of its daemon, micad, checks a cluster before an upgrade, suspends and resumes a node's computers around a reboot, shows a computer's screen, and builds and pushes plugins.",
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
		parent("computer", "use a computer",
			described(leaf("screen", "show a computer's screen on a page of this machine, with its pointer and keyboard", computerScreen), computerScreenLong, computerScreenExample)),
		parent("plugin", "build a workspace plugin from a devcontainer Feature and push it to a registry",
			described(leaf("build <feature>", "build a plugin on each base image into an OCI image layout", pluginBuild), pluginBuildLong, ""),
			described(leaf("push <layout> <repository>", "push a layout's plugins to a registry, signed with --sign-key", pluginPush), pluginPushLong, "")),
	)
	return root
}

// hostCommands is host: the check of the host mica runs on and the image cache of a packaged host.
func hostCommands() *cobra.Command {
	return parent("host", "check the host this runs on and put its image cache in place",
		described(leaf("check", "check that the host this runs on meets the conditions naru runs under", hostCheck),
			"check reads the host it runs on: the kernel release, Landlock, cgroup v2 and its controllers, nf_tables, IPv4 forwarding, KVM, tun, WireGuard and the file system of micad's image cache (naru ADR 0143, ADR 0087). It prints one line per condition, ok or missing with what meets it, and exits 1 when one is missing. It needs no client file.", ""),
		described(leaf("image-cache", "put micad's image cache on an ext4 with fs-verity in a file, where the host's file system has none", hostImageCache),
			"image-cache runs on the host, as root. Where the file system of /var/lib/mica/images takes no fs-verity, such as a desktop's ext4, it makes /var/lib/mica/images.ext4, a sparse ext4 with the verity feature, and starts var-lib-mica-images.mount, which the micad package ships and which mounts it there at every boot before micad starts (ADR 0087). Where the file exists it only starts the unit, and where the cache's file system takes fs-verity it does nothing, so it is safe to run again. It refuses to mount over an image cache that holds entries.", ""),
	)
}

// genCommands is gen: what writes files, offline.
func genCommands() *cobra.Command {
	return parent("gen", "write a package host's configuration",
		leaf("micad-config", "render micad's configuration on a packaged host from a template and the guest manifest", genMicadConfig),
	)
}
