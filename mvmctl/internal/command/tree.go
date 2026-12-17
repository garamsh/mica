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
	personNotice = stderr
	defer func() { personNotice = io.Discard }()
	return root.Execute()
}

const signerLong = `ca prints the certificates of the signer's authorities as PEM, each after a comment line with the
SHA-256 of its public key, which is what a seed's --orch-ca-sha256 takes for the orch authority. It needs
no person file: the certificates are public.

authorise-replica signs root's authorisation for the signer of a host to receive the authorities: pass the
file to mvm-signer join. bundle writes the authorities sealed to the recovery key. restore signs on this
machine root's request, for --ttl and at most 23h, that the signer of --host-id restores itself
from that bundle at its start: pass the file to gen node --signer-restore-authorisation, beside the
bundle and the paths on the Node of the recovery key and its passphrase file. It restores any blank
signer of that host until it expires, so remove spec.signer.restore once the signer is restored. Those three are root's. reissue-root is the recovery key's, for an operator who lost root's person file:
it signs on this machine a once-only request for a new root certificate for the request --csr names,
and the signer revokes the old root. Its --recovery-key and --passphrase-file are local files.

rotate-host makes a new key for --host-id, has the signer issue a host certificate for it, installs the pair on
the host at --host through its API as --admin, verified against --host-ca, and, once the host reports to orch with it,
has the signer revoke every older serial it holds for the host. A failure before that leaves the old pair valid
and in use; the new key is sent to the host and written nowhere else. Its --host-ca is also the host's authority, so it
reaches the signer through the Node API of --endpoint unless --socket or --config is given. register-host records the serial of the certificate --cert, one another authority issued, such as a pair an earlier gen node wrote offline, for a host
the signer did not admit, so that rotate-host can revoke it. lookup-host lists every serial the signer holds for --host-id and whether each is
revoked, and revoke-host revokes all of them in one signed list, for a host that is lost; a host the signer holds no serial for is refused, and
register-host is what records one. revoke-orch revokes every serial a signer holds for the orch member --name,
the renewals the member made among them. A member's renewals are recorded only at the signer that issued them,
its own, so revoke-orch asks every signer given, each --socket or each --endpoint, and reports one that holds
none; give it every signer. All of them are root's or an operator's.

Each takes exactly one of --socket, the one mvm-signer serves on this host, and --config, an admin's client
file for a Node's API, which forwards to the signer of --endpoint. The signer checks every request's signature
itself, so the client file alone does not authorise anything.`

const operatorLong = `The admin file is root's (to add) or an operator's (to revoke) encrypted person file. A command that calls the
signer takes exactly one of --socket, the one mvm-signer serves on this host, and --config, an admin's client
file for a Node's API, which forwards to the signer of --endpoint. The CSR is a DER or PEM PKCS #10 request the person made.

renew renews the certificate of your own person file, --identity, in its last 90 days, through orch (--orch-url
with --orch-ca) or straight to the signer (--socket or --config). It makes a new key here, and replaces the file
with the new key and certificate under the same passphrase; the previous certificate is revoked. Until the file is
replaced the new key is kept, encrypted, in <file>.renewing, so a run whose answer was lost asks again for the same
key. Through orch that works only until orch has the list that revokes the previous certificate; after that, ask the
signer. Every command that opens a person file in its last 90 days warns that it is due.

revoke --name revokes every certificate of a person's name issued until now, by any signer: a person whose file is
lost, or whose renewals are not all known. A certificate issued after it is valid. Only root revokes root by name.`

const setupSingleHostLong = `single-host runs on the host, as root, once the packages mvmd, mvm-hostd and mvm-signer are
installed with a VMM, and sets it up as a single host (ADR 0089, docs/operations/naru/set-up-a-single-host.md).
It checks the conditions naru runs under first, and where the image cache's is the one unmet, does what host
image-cache does. It writes mvmd's template where there is none, makes the signer's authorities and root's
person file in /var/lib/mvmctl/single-host, writes the flags of mvm-signer and mvm-hostd, enables and starts
mvm-signer, mvmd, sluice and mvm-hostd in single-host mode with the Machine API on 127.0.0.1:7600, issues
--caller a certificate under /var/lib/mvmctl/callers/<caller>, given to --user, and waits until the Machine
API answers it. A step already done is kept, so it is safe to run again; a caller's certificate is issued
again within its last 30 days.

Standard output is one line of JSON: state ready with the Machine API's URL, the zone and the paths of the
caller's certificate, key and authority; no-kvm or host-unfit with the unmet conditions; or failed with the
error. It exits 0 when ready, 3 without KVM, 4 when another condition is unmet, and 1 when it failed. A
host without KVM or with an unmet condition is left as it was.`

// newRoot is the tree of mvmctl's commands. Every command is built afresh, so the values its flags
// hold are those of one run.
func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "mvmctl",
		Short:         "the operator's tool for a naru cluster",
		Long:          "mvmctl writes each Node's user data and the host profile, makes each operator's identity, and calls the Node API, the host API, the signer and orch.",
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
		leaf("version", "print the Node's version, boot ID and uptime", version),
		leaf("services", "list the Node's services and their state", services),
		leaf("logs <service>", "print a service's kept log, and with -f each new line", logs),
		parent("get", "read the Node's configuration", leaf("config", "print the Node's configuration and its status as YAML", getConfig)),
		leaf("apply", "merge a patch into the Node's configuration", apply),
		leaf("reboot", "stop the Node's services and reboot it", reboot),
		leaf("upgrade", "send a host upgrade bundle, or print the boot slot and how the last upgrade ended", upgradeCmd),
		leaf("reset", "remove the host's stored configuration or data by scope and reboot it", hostReset),
		hostCommands(),
		parent("setup", "set the host this runs on up",
			described(leaf("single-host", "set this host up as a single host and issue a caller its certificate, as root", setupSingleHost), setupSingleHostLong, "")),
		parent("microvm", "create, read and stop the microVMs a host runs",
			leaf("create", "create a microVM, from an image or in the OS form", microvmCreate),
			leaf("get <name>", "print a microVM", microvmGet),
			leaf("list", "list the microVMs", microvmList),
			leaf("stop <name>", "stop a microVM", microvmLifecycle("stop")),
			leaf("start <name>", "start a stopped microVM", microvmLifecycle("start")),
			leaf("delete <name>", "delete a microVM", microvmDelete),
			leaf("snapshot <name>", "snapshot a microVM", microvmSnapshot),
			parent("fence", "read and renew a microVM's fence",
				leaf("get <name>", "print a microVM's fence", fenceGet),
				leaf("renew <name>", "renew a microVM's fence", fenceRenew)),
		),
		parent("snapshot", "list, read, delete and resume the snapshots a host keeps",
			leaf("list", "list the snapshots", snapshotList),
			leaf("get <name>", "print a snapshot", snapshotGet),
			leaf("delete <name>", "delete a snapshot", snapshotDelete),
			leaf("resume <name>", "start a microVM from a snapshot", snapshotResume)),
		parent("orch", "set up, back up and restore orch",
			leaf("init", "write orch's recovery key, encrypted, and its public half", orchInit),
			leaf("ca", "print the orch authority's certificate and its SHA-256, from the signer", signerCA("orch")),
			leaf("backup", "take a sealed snapshot of orch now", orchBackup),
			leaf("restore", "open a sealed snapshot, and write or push the plain one", orchRestore),
			leaf("csr", "make orch's key and certificate request", orchCSR),
			leaf("issue", "issue orch's certificate through the signer", orchIssue)),
		parent("caller", "register, grant and revoke a use of the Machine API",
			leaf("token", "write a one-time token a caller registers with, as root", callerToken),
			leaf("credential", "issue a caller's certificate and key through the signer, as root: for tests and recovery", callerCredential),
			leaf("grant", "replace the domains a caller may publish aliases in, as root or an operator", callerGrant),
			leaf("revoke", "revoke every certificate of a caller by its name, as root or an operator", callerRevoke)),
		parent("gateway-key", "add, list and remove the keys a secret's value is sealed to for the egress gateways",
			leaf("add <file>", "add a gateway key from its public half, PEM as openssl pkey -pubout writes it", gatewayKeyAdd),
			leaf("list", "list the gateway keys", gatewayKeyList),
			leaf("remove <id>", "remove a gateway key no secret is sealed to", gatewayKeyRemove)),
		parent("enroll-key", "create and revoke the keys that enroll hosts",
			leaf("create", "create an enrollment key", enrollKeyCreate),
			leaf("revoke <id>", "revoke an enrollment key", enrollKeyRevoke)),
		parent("group", "declare groups of microVMs orch keeps at their count",
			leaf("apply", "declare a group from a file", groupApply),
			leaf("get <name>", "print a group", groupGet),
			leaf("list", "list the groups", groupList),
			leaf("delete <name>", "delete a group", groupDelete)),
		parent("machine", "read every caller's Machines, move one to another host, and forget abandoned volumes",
			leaf("list", "list every caller's Machines with their hosts and moves", machineList),
			leaf("get <caller>/<name>", "print one Machine", machineGet),
			leaf("move <caller>/<name>", "move a Machine to another host by stop, copy and start, or cancel its move", machineMove),
			parent("abandoned-volumes", "the volumes left on abandoned hosts, and the source copies of moves whose target was",
				leaf("list", "list the volumes of each Machine's epoch left behind", abandonedVolumesList),
				leaf("delete <caller>/<name>", "delete the volumes of one Machine's epoch left behind", abandonedVolumesDelete))),
		parent("network", "declare the virtual networks orch gives every host",
			leaf("apply", "declare a network from a file", networkApply),
			leaf("get <name>", "print a network", networkGet),
			leaf("list", "list the networks", networkList),
			leaf("delete <name>", "delete a network", networkDelete)),
		parent("address-pool", "declare the LAN address ranges exposures draw their addresses from",
			leaf("apply", "declare a pool from a file", addressPoolApply),
			leaf("list", "list the pools", addressPoolList),
			leaf("delete <name>", "delete a pool no exposure draws from", addressPoolDelete)),
		parent("exposure", "declare a LAN address that forwards to a network's members, list the addresses orch holds and release one",
			leaf("apply", "declare an exposure from a file", exposureApply),
			leaf("get <network> <id>", "print one exposure", exposureGet),
			leaf("list", "list every network's exposures", exposureList),
			leaf("delete <network> <id>", "start the release of one exposure's address", exposureDelete)),
		parent("proxy-exposure", "declare a LAN address that the holding host's mvm-proxy answers on, list them and release one",
			leaf("apply", "declare a proxy exposure from a file", proxyExposureApply),
			leaf("get <id>", "print one proxy exposure", proxyExposureGet),
			leaf("list", "list the proxy exposures", proxyExposureList),
			leaf("delete <id>", "start the release of one proxy exposure's address", proxyExposureDelete)),
		described(parent("operator", "issue, renew and revoke operators through mvm-signer, and make an identity's key",
			leaf("add", "issue an operator's certificate", operatorAdd),
			leaf("renew", "renew your person file's certificate for a new key", operatorRenew),
			leaf("revoke", "revoke an operator's certificate, or every certificate of a person's name", operatorRevoke),
			leaf("request", "make an identity's key and certificate request", operatorRequest),
			leaf("person", "write an identity's encrypted person file", operatorPerson)), operatorLong, ""),
		described(parent("signer", "use mvm-signer: its authorities, bundle, replicas and root",
			leaf("ca", "print the signer's authorities", signerCA("orch", "operator", "host")),
			leaf("authorise-replica", "sign root's authorisation for a signer replica", signerAuthoriseReplica),
			leaf("bundle", "write the authorities sealed to the recovery key", signerBundle),
			leaf("rotate-host", "replace a host's key pair through the signer: install the new pair on the host, then revoke the old serials", signerRotateHost),
			leaf("register-host", "record the serial of a host's offline certificate so rotate-host can revoke it", signerRegisterHost),
			leaf("lookup-host", "list every serial the signer holds for a host ID", signerLookupHost),
			leaf("revoke-host", "revoke every serial the signer holds for a host ID, for a host that is lost", signerRevokeHost),
			leaf("revoke-orch", "revoke every serial each signer holds for an orch member, its renewals among them", signerRevokeOrch),
			leaf("reissue-root", "sign a request for a new root certificate with the recovery key", signerReissueRoot),
			leaf("restore", "sign root's request that a blank signer restore itself from a bundle", signerRestore)), signerLong, ""),
		parent("plugin", "build a workspace plugin from a devcontainer Feature and push it to a registry",
			described(leaf("build <feature>", "build a plugin on each base image into an OCI image layout", pluginBuild), pluginBuildLong, ""),
			described(leaf("push <layout> <repository>", "push a layout's plugins to a registry, signed with --sign-key", pluginPush), pluginPushLong, "")),
		parent("extension", "store, list and remove system extension images on a Node",
			leaf("add <naru-orch-ext-tag.sqfs>", "store a system extension image on the Node (the admin role)", extensionAdd),
			leaf("list", "list the images the Node stores and whether each is mounted", extensionList),
			leaf("remove <sha256>", "remove an image that is not mounted", extensionRemove)),
		leaf("events", "list orch's newest events, or one group's", events),
		leaf("console", "serve a web console on this workstation", consoleCmd),
	)
	return root
}

// hostCommands is host: the host API's information about the host itself, its networks, peers,
// tunnel and boot sets, what orch does with the hosts of a fleet, and the check of the host mvmctl
// runs on.
func hostCommands() *cobra.Command {
	return runnableParent("host", "print the host the host API answers for, and manage the hosts of a fleet", hostInfo,
		described(leaf("check", "check that the host this runs on meets the conditions naru runs under", hostCheck),
			"check reads the host it runs on, not one the host API answers for: the kernel release, Landlock, cgroup v2 and its controllers, nf_tables, IPv4 forwarding, KVM, tun, WireGuard and the file system of mvmd's image cache (naru ADR 0143, ADR 0087). It prints one line per condition, ok or missing with what meets it, and exits 1 when one is missing. It needs no client file.", ""),
		described(leaf("image-cache", "put mvmd's image cache on an ext4 with fs-verity in a file, where the host's file system has none", hostImageCache),
			"image-cache runs on the host, as root. Where the file system of /var/lib/mvmd/images takes no fs-verity, such as a desktop's ext4, it makes /var/lib/mvmd/images.ext4, a sparse ext4 with the verity feature, and starts var-lib-mvmd-images.mount, which the mvmd package ships and which mounts it there at every boot before mvmd starts (ADR 0087). Where the file exists it only starts the unit, and where the cache's file system takes fs-verity it does nothing, so it is safe to run again. It refuses to mount over an image cache that holds entries.", ""),
		parent("boot-set", "add a release's boot set to the host, or remove one",
			leaf("add <naru-node-version.json>", "add the kernel and initramfs a release's manifest names, with no reboot", bootSetAdd),
			leaf("remove <name>", "remove a boot set", bootSetRemove)),
		parent("network", "the host's own networks (mvmctl network is the management plane's)",
			leaf("put <name>", "create or replace a network", hostNetworkPut),
			leaf("get <name>", "print a network", hostNetworkGet),
			leaf("list", "list the networks", hostNetworkList),
			leaf("delete <name>", "delete a network", hostNetworkDelete)),
		parent("peers", "the hosts this host's tunnel reaches",
			leaf("get", "print the peers", hostPeersGet),
			leaf("set", "replace the peers with a file's", hostPeersSet)),
		leaf("tunnel", "print the host's WireGuard tunnel", hostTunnel),
		leaf("list", "list the admitted hosts with the prefix orch allocated for each", hostList),
		leaf("pending", "list the hosts waiting to be admitted", hostPending),
		leaf("admit <id>", "admit a pending host", hostAdmit),
		leaf("label <id>", "replace a host's region and labels", hostLabel),
		leaf("drain <id>", "stop placing on a host and move its members off it", hostDrain("drain")),
		leaf("undrain <id>", "place on a host again", hostDrain("undrain")),
		leaf("get <id>", "print an admitted host as orch records it, with its abandonment", hostGet),
		described(leaf("abandon <id>", "declare a fenced host gone: revoke it and mark its Machines lost", hostAbandon),
			"abandon declares a host that is fenced, so it runs nothing, gone for good. Orch records the abandonment, forwards your signed revocation of every certificate the host holds to the signer, takes the host out of every peer list and route, and marks its Machines lost. A repeat retries only the revocation.", ""),
		leaf("grant-proxy <id>", "let a host's proxy take the routing table and reach Machines", hostProxy("grant")),
		leaf("revoke-proxy <id>", "take a host's proxy role back", hostProxy("revoke")),
		leaf("install-seed", "write the NoCloud drive a new host boots the installer with (offline)", hostInstallSeed),
		parent("profile", "the fleet-wide inputs orch builds each joined host from",
			leaf("set", "give orch the host profile", hostProfileSet),
			leaf("get", "print orch's host profile", hostProfileGet)),
		described(leaf("remove <id>", "forget a host and free its Machine prefix", hostRemove),
			"remove forgets a host and frees its Machine prefix. Its certificate stays valid: operator revoke ends it.", ""),
	)
}

// genCommands is gen: what writes files, offline.
func genCommands() *cobra.Command {
	return parent("gen", "write the host profile, Node user data and a package host's configuration",
		leaf("host-profile", "write the fleet-wide inputs orch builds each joined host's configuration from", genHostProfile),
		leaf("node", "write a Node's user data", genNode),
		leaf("mvmd-config", "render mvmd's configuration on a packaged host from a template and the guest manifest", genMvmdConfig),
		leaf("cluster-host", "write one unit's flags on a member of a new cluster of package hosts, from the cluster file", genClusterHost),
	)
}
