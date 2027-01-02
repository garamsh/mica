//! What the boot asks of the guest's kernel, as seams: the real implementations are in `mounts`
//! and `network` and the power-off below, and tests substitute their own.

use std::io;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use nix::sys::reboot::{RebootMode, reboot};
use thiserror::Error;

use crate::description::{BootFile, NetworkConfig};
use crate::end_method::EndMethodCell;
use crate::user::Users;
use crate::uuid::{Filesystem, Uuid};

/// The mounts of the boot. Where each filesystem is mounted is the implementation's.
pub trait Mounts: Send + Sync {
    /// Mount the pseudo filesystems the agent needs (devices, pseudo-terminals, process
    /// information, kernel information) and attach the console to the agent's standard streams.
    fn prepare(&self) -> io::Result<()>;

    /// The block device whose `filesystem` carries `uuid`; an error when none or several do.
    fn find_device(&self, filesystem: Filesystem, uuid: &Uuid) -> io::Result<PathBuf>;

    /// Mount the image's EROFS from `device`, read-only.
    fn mount_image(&self, device: &Path) -> io::Result<()>;

    /// Mount the root disk's ext4 from `device`, with the directories the overlay needs on it.
    fn mount_root_disk(&self, device: &Path) -> io::Result<()>;

    /// Overlay the root disk on the image.
    fn overlay(&self) -> io::Result<()>;

    /// Make the overlay the root of this process and of every command it starts.
    fn switch_root(&self) -> io::Result<()>;

    /// Place `files` over the booted root: their content in a filesystem in memory that only the
    /// agent mounts, each bound read-only onto its path, with the directories and the empty target
    /// it needs created. Nothing is written to the root disk, and no error shows content.
    fn place_files(&self, files: &[BootFile]) -> io::Result<()>;

    /// Mount the virtio-fs device `tag` read-write at `path` in the booted root, with no device
    /// nodes and no set-user-id files. `path` is resolved as a disk's mount path is, following no
    /// link out of the root, and its directories are created.
    fn mount_host_directory(&self, tag: &str, path: &str) -> io::Result<()>;
}

/// The trees of the booted root a plugin's layers are merged over, by the name of the root's
/// directory, in the order they are merged.
pub const MERGED_TREES: [&str; 3] = ["usr", "opt", "etc"];

/// The plugin layers of a running guest and the overlays of `MERGED_TREES` they are merged in
/// (ADR 0122 item 4). The boot mounts each tree's overlay over the image's own tree alone; this
/// changes what is merged afterwards.
pub trait Layers: Send + Sync {
    /// Mount the EROFS that carries `uuid` read-only, and return the directory it is mounted at.
    /// A layer already mounted is returned as it is, not mounted twice.
    fn mount(&self, uuid: &Uuid) -> io::Result<PathBuf>;

    /// Detach the layer mounted for `uuid` lazily: an overlay or a process that still uses it
    /// keeps it until it is done. A layer not mounted is left as it is.
    fn unmount(&self, uuid: &Uuid) -> io::Result<()>;

    /// The text of the image's own `os-release`, as the image holds it under `etc` or `usr/lib`.
    fn image_os_release(&self) -> io::Result<String>;

    /// The text of the file at `relative` under the mounted layer `layer`, or `None` when it has
    /// none.
    fn read(&self, layer: &Path, relative: &str) -> io::Result<Option<String>>;

    /// Make `tree`, one of `MERGED_TREES`, the overlay of `lowers` (each the directory to merge,
    /// the highest first; one that does not exist is left out) over the image's own tree, with
    /// the root disk's directory as its upper. The new overlay is mounted beneath the one there
    /// and the old one detached lazily, so the tree is never unmounted and a process keeps the
    /// files it has open.
    fn merge(&self, tree: &str, lowers: &[PathBuf]) -> io::Result<()>;
}

/// The Machine's network, as the boot and a restore configure it.
pub trait Network: Send + Sync {
    /// Make `config` the interface's whole configuration: what an earlier call applied is
    /// removed, so a repeat of one call changes nothing.
    fn apply(&self, config: &NetworkConfig) -> io::Result<()>;
}

/// Ending the Machine. Neither `power_off` nor `restart` returns on success, so a call that
/// returns has failed.
pub trait Power: Send + Sync {
    /// Power the Machine off.
    fn power_off(&self) -> io::Result<()>;

    /// Restart the Machine, for when powering off did not end it.
    fn restart(&self) -> io::Result<()>;

    /// Wait for ever, once neither of the others has ended the Machine. It returns only in a
    /// test.
    fn halt(&self);
}

/// The kernel command line the Machine booted with.
pub trait KernelCommandLine: Send + Sync {
    /// The whole line.
    fn read(&self) -> io::Result<String>;
}

/// The kernel's random pool, after a restore.
pub trait Entropy: Send + Sync {
    /// Mix `bytes` into the pool and count them as entropy, then make the kernel reseed its
    /// generator from the pool at once.
    fn mix_and_reseed(&self, bytes: &[u8]) -> io::Result<()>;
}

/// The wall clock.
pub trait Clock: Send + Sync {
    /// Set the wall clock to `unix_nanos` nanoseconds after the Unix epoch.
    fn set_realtime(&self, unix_nanos: i64) -> io::Result<()>;
}

/// The name the guest gives itself and its machine ID, which a restore into a new workspace
/// replaces (ADR 0172).
pub trait MachineIdentity: Send + Sync {
    /// Set the kernel's hostname and `/etc/hostname` to `hostname`, and `/etc/machine-id` to
    /// `machine_id`, each file only where the guest's `/etc` exists.
    fn take(&self, hostname: &str, machine_id: &str) -> io::Result<()>;
}

/// What a hot-plugged disk looks like to the guest.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DiskDevice {
    /// The block device's name, for example `vdb`.
    pub name: String,
    /// Its size in bytes.
    pub size_bytes: u64,
    /// Whether it is read-only.
    pub read_only: bool,
}

/// Where a disk's filesystem is mounted in the booted root, as `FindDisk` asks for it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DiskMount {
    /// The absolute, clean path.
    pub path: String,
    /// Whether the mount is read-only.
    pub read_only: bool,
}

/// Why a disk call failed.
#[derive(Debug, Error)]
pub enum DiskError {
    /// The kernel has the device claimed: it is mounted, held or in use as swap.
    #[error("the disk is in use")]
    InUse,
    /// The filesystem the agent mounted for the disk is busy, so it is not unmounted.
    #[error("the filesystem mounted at {0} is busy")]
    MountBusy(String),
    /// The call conflicts with what the agent already holds, and nothing was changed.
    #[error("{0}")]
    Conflict(String),
    /// The agent never found the disk.
    #[error("the agent has no record of the disk")]
    Unknown,
    /// The kernel's answer was not one device, or a call failed.
    #[error("the disk call failed: {0}")]
    Failed(#[source] io::Error),
}

/// The disks hot-plugged into the Machine. An implementation serialises its calls and keeps the
/// record of which device each disk ID is.
pub trait Disks: Send + Sync {
    /// Record the block devices present now as accounted for, which no `find` takes. Called once,
    /// after the kernel's device tree is mounted and before the agent listens. An error is a
    /// listing that failed, and the agent does not go on without it.
    fn account_for_boot(&self) -> io::Result<()>;

    /// Rescan for the one block device not accounted for and record it as `disk_id`, with the
    /// mount it is to have; a `disk_id` the agent holds returns its record, and one it released
    /// is found by a rescan as a new one is. The mount is made by `mount_recorded` for a record
    /// made before it, and by this call for one made after. A repeat that asks for another mount
    /// than the record has is a `Conflict`, as is a second record for one path.
    fn find(&self, disk_id: &str, mount: Option<&DiskMount>) -> Result<DiskDevice, DiskError>;

    /// Mount the filesystem of every record that has a mount and is not mounted, in the booted
    /// root, and from then on mount at `find`. Called once, by the boot, after the files are
    /// placed.
    fn mount_recorded(&self) -> Result<(), DiskError>;

    /// Give the root of each filesystem the agent mounts read-write, as `mkfs.ext4` left it, to
    /// `uid` and `gid`: those already mounted now, and every one mounted afterwards. A root
    /// directory the workload has used is left as it is, as is a read-only mount, and 0:0 changes
    /// nothing. Called once, by the boot, with the identity of the entrypoint.
    fn set_owner(&self, uid: u32, gid: u32) -> Result<(), DiskError>;

    /// Unmount what the agent mounted for `disk_id`, then remove the device unless it is in use,
    /// and keep the record as released, so a repeat succeeds. A `disk_id` never found is
    /// `Unknown`; a busy mount is `MountBusy`.
    fn release(&self, disk_id: &str) -> Result<(), DiskError>;

    /// Read the size of the device recorded as `disk_id` again, and grow the filesystem the agent
    /// mounted for it to fill the device. Returns the size in bytes. A disk with no mount only has
    /// its size read; a `disk_id` never found, or released, is `Unknown`.
    fn grow(&self, disk_id: &str) -> Result<u64, DiskError>;
}

/// The device of the memory the guest shares with the host.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SharedMemoryDevice {
    /// Its name; its node is `/dev/<name>`.
    pub name: String,
    /// How many bytes a program can map.
    pub size_bytes: u64,
}

/// The memory the guest shares with the host, of which a Machine has at most one.
pub trait SharedMemory: Send + Sync {
    /// Rescan for the device and return it. A repeat returns the same one.
    fn find(&self) -> io::Result<SharedMemoryDevice>;

    /// Remove the device, and return when it is gone; with none there it does nothing. A program
    /// that still has it mapped gets `SIGBUS` at its next access.
    fn release(&self) -> io::Result<()>;
}

/// What the kernel reports of the guest's size.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct GuestSize {
    /// The vCPUs online.
    pub vcpus: u32,
    /// The kernel's total memory, in bytes.
    pub memory_bytes: u64,
}

/// The guest's vCPUs and memory.
pub trait Resources: Send + Sync {
    /// Bring present, offline vCPUs online in number order, only while fewer than `target` are
    /// online, then report what the kernel has. At or above `target` nothing is written. An error
    /// names the CPU that did not come online.
    fn online_vcpus(&self, target: u32) -> io::Result<GuestSize>;
}

/// Where a Pod's volume keeps its data (ADR 0193 item 7.1).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Medium {
    /// The directory `volumes/<name>` of the root disk.
    Disk,
    /// A tmpfs of the guest.
    Memory,
    /// An image volume: the attached EROFS of this filesystem UUID, read-only.
    Image(crate::Uuid),
    /// A claim volume (ADR 0221): the directory `volume` of the ext4 of this filesystem UUID.
    Claim {
        /// The filesystem UUID of the claim's disk.
        disk: crate::Uuid,
        /// The group its top directory takes, with the setgid bit; 0 for none.
        fs_group: u32,
    },
}

/// A Pod's `emptyDir` volume, parsed.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VolumeSpec {
    /// The name containers bind it by.
    pub name: String,
    /// Where its data lives.
    pub medium: Medium,
    /// Its bound in bytes; 0 for none, which a memory volume takes as half the guest's memory.
    pub size_bytes: u64,
}

/// The kernel side of a Pod-form guest (ADR 0193 item 3): its own root, its cgroups, its volumes
/// and each container's root and namespaces.
pub trait Pod: Send + Sync {
    /// Mount the root disk's ext4 from `device` with project quotas enforced.
    fn mount_root_disk(&self, device: &Path) -> io::Result<()>;

    /// Make a tmpfs of the agent's own the root, with the root disk and the pseudo filesystems
    /// moved into it, so each container's mount namespace can `pivot_root` out of it.
    fn switch_root(&self) -> io::Result<()>;

    /// Mount cgroup v2 with its `pod` group, the Pod's `/dev/shm`, write `/etc/hosts` and
    /// `/etc/hostname` from `network` and the kernel's hostname, and make `volumes`. With
    /// `share_process_namespace`, start the reaper that is PID 1 of the Pod's one PID namespace.
    fn prepare(
        &self,
        volumes: &[VolumeSpec],
        network: &crate::NetworkConfig,
        share_process_namespace: bool,
    ) -> io::Result<()>;

    /// Give `/etc/hosts`, which every container has, the addresses of `network` and the kernel's
    /// hostname. What a program or a person wrote there stays.
    fn write_hosts(&self, network: &crate::NetworkConfig) -> io::Result<()>;

    /// Make the root of `container` over the image mounted at `image`, its cgroup and its mount
    /// namespace. Nothing runs in it yet.
    fn create(
        &self,
        container: &crate::ContainerSpec,
        image: &Path,
    ) -> io::Result<Arc<dyn Sandbox>>;

    /// Remove the writable layer the root disk keeps for the container `name`, which the agent
    /// holds no record of because the guest booted again since it was made. Nothing to remove is
    /// a success.
    fn remove_layer(&self, _name: &str) -> io::Result<()> {
        Ok(())
    }

    /// Write out what the guest holds of the claim volumes, and fail when any of it was lost
    /// since they were mounted.
    fn sync_claims(&self) -> io::Result<()> {
        Ok(())
    }

    /// Freeze the filesystems of the claim volumes; one already frozen stays so.
    fn freeze_claims(&self) -> io::Result<()> {
        Ok(())
    }

    /// Thaw the filesystems of the claim volumes; one not frozen is left as it is.
    fn thaw_claims(&self) -> io::Result<()> {
        Ok(())
    }
}

/// One container's root, namespaces and cgroup, as `Pod::create` made them.
pub trait Sandbox: Send + Sync {
    /// The container's root, as the agent reaches it; its file calls resolve beneath it.
    fn root(&self) -> &Path;

    /// Make `command` start in the container: in its mount namespace, its cgroup, with its
    /// capabilities and `no_new_privs`, in `working_dir` (`/` when empty). `process` is set for the
    /// container's own process, which mounts the container's `/proc` as PID 1 of its namespace.
    /// It runs before the command takes on its user.
    fn enter(&self, command: &mut std::process::Command, working_dir: &str, process: bool);

    /// Spawn `command`, which `enter` prepared, in the container's PID namespace: the Pod's one
    /// when it shares one, otherwise a new one for its `process` and the process's for any other.
    fn spawn(
        &self,
        command: &mut tokio::process::Command,
        process: bool,
    ) -> io::Result<tokio::process::Child>;

    /// Kill every process of the container's cgroup.
    fn kill(&self) -> io::Result<()>;

    /// Make `tree`, one of `MERGED_TREES`, of the container's root the overlay of `lowers` over
    /// the image's own tree, as `Layers::merge` does for the guest's.
    fn merge(&self, tree: &str, lowers: &[PathBuf]) -> io::Result<()>;

    /// Remove the container's root, its writable layer and its cgroup. Its processes have ended.
    fn delete(&self) -> io::Result<()>;
}

/// Where the agent writes the lines that say why it ended, which the VMM's console carries to
/// the daemon.
pub trait Console: Send + Sync {
    /// Write one line.
    fn line(&self, text: &str);
}

/// The kernel-facing parts the agent is composed with.
#[derive(Clone)]
pub struct System {
    /// The mounts of the boot.
    pub mounts: Arc<dyn Mounts>,
    /// The Machine's network.
    pub network: Arc<dyn Network>,
    /// Powering the Machine off.
    pub power: Arc<dyn Power>,
    /// The console.
    pub console: Arc<dyn Console>,
    /// The kernel's random pool.
    pub entropy: Arc<dyn Entropy>,
    /// The wall clock.
    pub clock: Arc<dyn Clock>,
    /// The guest's hostname and machine ID.
    pub identity: Arc<dyn MachineIdentity>,
    /// The disks hot-plugged into the Machine.
    pub disks: Arc<dyn Disks>,
    /// The memory the guest shares with the host.
    pub shared_memory: Arc<dyn SharedMemory>,
    /// The guest's vCPUs and memory.
    pub resources: Arc<dyn Resources>,
    /// The plugin layers and the overlays they are merged in.
    pub layers: Arc<dyn Layers>,
    /// The kernel command line.
    pub command_line: Arc<dyn KernelCommandLine>,
    /// The guest's accounts, and how a command takes on a user.
    pub users: Arc<dyn Users>,
    /// The kernel side of a Pod-form guest.
    pub pod: Arc<dyn Pod>,
    /// The method that ends the Machine, set once the agent has read `command_line`.
    pub end_method: EndMethodCell,
}

/// Ends the Machine through the `reboot` system call.
#[derive(Debug, Default)]
pub struct LinuxPower;

impl Power for LinuxPower {
    fn power_off(&self) -> io::Result<()> {
        nix::unistd::sync();
        reboot(RebootMode::RB_POWER_OFF)
            .map(|never| match never {})
            .map_err(io::Error::from)
    }

    fn restart(&self) -> io::Result<()> {
        nix::unistd::sync();
        reboot(RebootMode::RB_AUTOBOOT)
            .map(|never| match never {})
            .map_err(io::Error::from)
    }

    fn halt(&self) {
        loop {
            std::thread::sleep(std::time::Duration::from_secs(3600));
        }
    }
}

/// Writes to the standard error, which `Mounts::prepare` attached to the console.
#[derive(Debug, Default)]
pub struct LinuxConsole;

impl Console for LinuxConsole {
    fn line(&self, text: &str) {
        eprintln!("{text}");
    }
}
