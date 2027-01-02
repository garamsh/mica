//! The kernel side of a Pod-form guest on Linux (ADR 0193 items 2, 3 and 7.1): a tmpfs of the
//! agent's own as the root, cgroup v2 with a group per container, ext4 project quotas, the Pod's
//! volumes, and each container's root, mount namespace and PID namespace.
//!
//! A container's root is assembled in the agent's mount namespace under
//! `/run/mica/containers/<name>/root`, a shared mount, so what the agent mounts there later (a
//! plugin's trees) reaches the container's namespace, a slave copy that has pivoted into it.
//!
//! The guest has no user namespace and no device cgroup, so a container's root keeps
//! `CAP_MKNOD` over the guest's devices. Every mount a container can write to is `nodev`: its
//! root and trees, its `/dev`, its volumes and the root disk beneath them, so a device node it
//! makes, the root disk's included, does not open. Its standard devices are binds from the
//! guest's `/dev`, mounts of their own that `nodev` on `/dev` does not reach.

use std::collections::HashMap;
use std::ffi::CString;
use std::fs::{self, File};
use std::io::{self, Seek};
use std::net::IpAddr;
use std::os::fd::{AsRawFd, BorrowedFd, OwnedFd};
use std::os::unix::ffi::OsStrExt;
use std::os::unix::fs::{MetadataExt, OpenOptionsExt, PermissionsExt};
use std::os::unix::process::CommandExt;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use nix::fcntl::OFlag;
use nix::mount::{MntFlags, MsFlags, mount, umount2};
use nix::sched::{CloneFlags, setns, unshare};
use nix::sys::stat::Mode;
use nix::unistd::{chdir, chroot, pivot_root};

use crate::containers::ContainerSpec;
use crate::description::NetworkConfig;
use crate::disks::{Ext4, grow_ext4};
use crate::exec::lock;
use crate::layers::{DISK_IN_ROOT, Paths, merge_at_boot, merge_tree};
use crate::mounts::{
    create_dir_if_absent, create_parents, find_block_device, free_initramfs, mount_at,
    place_files_in, resolve_target, resolve_within,
};
use crate::reaper::start_reaper;
use crate::restore::rewrite;
use crate::shared_memory;
use crate::system::{MERGED_TREES, Medium, Pod, Sandbox, VolumeSpec};
use crate::uuid::{Filesystem, Uuid};

/// Where the root disk is mounted before the switch, and the tmpfs that becomes the root.
const DISK: &str = "/mnt/disk";
const NEW_ROOT: &str = "/mnt/root";
/// Where each container's root, files and run state are, by its name.
const CONTAINERS: &str = "/run/mica/containers";
/// Where a memory or an image volume is mounted, by its name.
const MEMORY_VOLUMES: &str = "/run/mica/volumes";
/// Where the filesystem of a claim volume is mounted, by the volume's name, and the directory of it
/// that is the volume, so a container sees no `lost+found`.
const CLAIMS: &str = "/run/mica/claims";
const CLAIM_VOLUME: &str = "volume";
/// The reaper's root: an empty directory no one may write to.
const REAPER_ROOT: &str = "/run/mica/reaper";
/// The Pod's one `/dev/shm`.
const SHM: &str = "/run/mica/shm";
const CGROUP: &str = "/sys/fs/cgroup";
/// The cgroup under which each container has its own; the agent is outside it.
const POD_GROUP: &str = "/sys/fs/cgroup/pod";
const CONTROLLERS: &str = "+cpu +memory +pids";
/// The period of every container's `cpu.max`, in microseconds, and the least quota the kernel
/// takes.
const CPU_PERIOD: u64 = 100_000;
const CPU_QUOTA_MIN: u64 = 1_000;
/// The files of the agent's `/etc` bound over each container's, which the network's updates and
/// a restore's new identity rewrite in place.
const ETC_FILES: [&str; 3] = ["hosts", "hostname", "resolv.conf"];
/// The devices of a container's `/dev`, bound from the guest's.
const DEVICES: [&str; 6] = ["null", "zero", "full", "random", "urandom", "tty"];
/// The links of a container's `/dev`, by name and target.
const DEVICE_LINKS: [(&str, &str); 5] = [
    ("ptmx", "pts/ptmx"),
    ("fd", "/proc/self/fd"),
    ("stdin", "/proc/self/fd/0"),
    ("stdout", "/proc/self/fd/1"),
    ("stderr", "/proc/self/fd/2"),
];
/// The size of the Pod's `/dev/shm`, the default a container runtime gives it.
const SHM_OPTIONS: &str = "mode=1777,size=65536k";
/// The paths of a container's `/proc` it may read but not write, and the one it may not read, which
/// `/dev/null` covers.
const PROC_READ_ONLY: [&str; 2] = ["/proc/sys", "/proc/sysrq-trigger"];
const PROC_MASKED: &str = "/proc/kcore";
/// How long a deleted container's cgroup has to empty after it is killed.
const EMPTY_WAIT: Duration = Duration::from_secs(5);

nix::ioctl_readwrite!(freeze_fs, b'X', 119, nix::libc::c_int);
nix::ioctl_readwrite!(thaw_fs, b'X', 120, nix::libc::c_int);
nix::ioctl_read!(fs_get_xattr, b'X', 31, FsXattr);
nix::ioctl_write_ptr!(fs_set_xattr, b'X', 32, FsXattr);

/// `struct fsxattr`, which `FS_IOC_FSGETXATTR` and `FS_IOC_FSSETXATTR` read and write.
#[repr(C)]
#[derive(Default)]
struct FsXattr {
    xflags: u32,
    extsize: u32,
    nextents: u32,
    projid: u32,
    cowextsize: u32,
    pad: [u8; 8],
}

/// A directory's new entries take its project ID.
const FS_XFLAG_PROJINHERIT: u32 = 0x200;
/// `quotactl(2)`'s `Q_SETQUOTA` and `PRJQUOTA`, and the block limits of `struct dqblk`.
const Q_SETQUOTA: u32 = 0x80_0008;
const PRJQUOTA: u32 = 2;
const QIF_BLIMITS: u32 = 1;
/// The unit of a quota's block limit.
const QUOTA_BLOCK: u64 = 1024;

/// The kernel side of a Pod-form guest, through the `mount`, cgroup and quota interfaces.
#[derive(Debug, Default)]
pub struct LinuxPod {
    /// The root disk's block device, which a quota names.
    device: Mutex<Option<PathBuf>>,
    /// Where each volume's data is, by its name, and whether every bind of it is read-only.
    volumes: Mutex<HashMap<String, (PathBuf, bool)>>,
    /// The Pod's one PID namespace, when its containers share one.
    shared_pid_ns: Mutex<Option<OwnedFd>>,
    /// The root of each claim volume's filesystem, open since it was mounted: a write-out through
    /// it reports every error since then.
    claims: Mutex<Vec<File>>,
    /// What `/etc/hosts` was last written with, once it was.
    named: Mutex<Option<Named>>,
}

/// What `/etc/hosts` says of the Machine itself: its hostname, at its address of each family.
#[derive(Debug, Clone)]
struct Named {
    addresses: [Option<IpAddr>; 2],
    hostname: String,
}

impl Named {
    fn new(network: &NetworkConfig, hostname: String) -> Self {
        Self {
            addresses: [
                network.ipv4.as_ref().map(|ipv4| ipv4.address.into()),
                network.ipv6.as_ref().map(|ipv6| ipv6.address.into()),
            ],
            hostname,
        }
    }

    /// The text of the file as the agent makes it: the loopback names and the Machine's.
    fn hosts(&self) -> String {
        let mut text =
            String::from("127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n");
        for address in self.addresses.iter().flatten() {
            text.push_str(&format!("{address}\t{}\n", self.hostname));
        }
        text
    }

    /// The text `hosts`, which says what the Machine was before, with what it is now. A name that a
    /// program or a person gave an address of the Machine goes with the address, and every other
    /// line stays.
    fn follow(&self, before: &Self, hosts: &str) -> String {
        let mut lines: Vec<String> = hosts.lines().map(str::to_owned).collect();
        for (was, now) in before.addresses.iter().zip(&self.addresses) {
            let was = was.map(|address| address.to_string());
            let its =
                |line: &String| was.is_some() && line.split_whitespace().next() == was.as_deref();
            let Some(now) = now else {
                lines.retain(|line| !its(line));
                continue;
            };
            let mut found = false;
            for line in lines.iter_mut().filter(|line| its(line)) {
                found = true;
                let names: Vec<_> = line
                    .split_whitespace()
                    .skip(1)
                    .map(|name| {
                        if name == before.hostname {
                            &self.hostname
                        } else {
                            name
                        }
                    })
                    .collect();
                *line = format!("{now}\t{}", names.join(" "));
            }
            if !found {
                lines.push(format!("{now}\t{}", self.hostname));
            }
        }
        lines.iter().map(|line| format!("{line}\n")).collect()
    }
}

/// The kernel's hostname.
fn hostname() -> io::Result<String> {
    Ok(nix::unistd::gethostname()?.to_string_lossy().into_owned())
}

/// A cgroup's `cpu.max` for a bound of `millis` thousandths of a vCPU; 0 is none.
fn cpu_max(millis: u64) -> String {
    if millis == 0 {
        return format!("max {CPU_PERIOD}");
    }
    let quota = millis.saturating_mul(CPU_PERIOD / 1000).max(CPU_QUOTA_MIN);
    format!("{quota} {CPU_PERIOD}")
}

/// A cgroup's `memory.max` for a bound of `bytes`; 0 is none.
fn memory_max(bytes: u64) -> String {
    if bytes == 0 {
        "max".into()
    } else {
        bytes.to_string()
    }
}

/// The options of a memory volume's tmpfs: its bound, or half the guest's memory without one.
fn memory_volume_options(size_bytes: u64) -> String {
    if size_bytes == 0 {
        "mode=1777,size=50%".into()
    } else {
        format!("mode=1777,size={size_bytes}")
    }
}

/// Give `dir` a project of its own, the directory's inode number, which each entry made in it
/// takes, and bound the project at `bytes` on the filesystem of `device`. The inode number is the
/// directory's for its life, so a restarted guest gives it the same project.
#[expect(
    unsafe_code,
    reason = "FS_IOC_FSSETXATTR and quotactl have no safe wrapper in a dependency"
)]
fn bound(device: &Path, dir: &Path, bytes: u64) -> io::Result<()> {
    let opened = File::open(dir)?;
    let project = u32::try_from(opened.metadata()?.ino())
        .map_err(|_| io::Error::other("the directory's inode number is above 32 bits"))?;
    let mut attr = FsXattr::default();
    // SAFETY: the descriptor is open for the call, and the pointer is to an `FsXattr`, the layout
    // of `struct fsxattr`, that lives through it.
    unsafe { fs_get_xattr(opened.as_raw_fd(), &mut attr) }.map_err(io::Error::from)?;
    attr.projid = project;
    attr.xflags |= FS_XFLAG_PROJINHERIT;
    // SAFETY: as above; the request only reads the structure.
    unsafe { fs_set_xattr(opened.as_raw_fd(), &attr) }.map_err(io::Error::from)?;

    // SAFETY: `dqblk` is plain integers, for which all zeros is a value.
    let mut limits: nix::libc::dqblk = unsafe { std::mem::zeroed() };
    limits.dqb_bhardlimit = bytes.div_ceil(QUOTA_BLOCK);
    limits.dqb_valid = QIF_BLIMITS;
    let special = CString::new(device.as_os_str().as_bytes())?;
    let command = i32::from_ne_bytes(((Q_SETQUOTA << 8) | PRJQUOTA).to_ne_bytes());
    let id = i32::from_ne_bytes(project.to_ne_bytes());
    // SAFETY: the device name is NUL-terminated and the limits are a `dqblk`, each living through
    // the call, which reads both.
    let set = unsafe {
        nix::libc::quotactl(
            command,
            special.as_ptr(),
            id,
            (&raw mut limits).cast::<nix::libc::c_char>(),
        )
    };
    if set == 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    }
}

/// Create `path`, an empty regular file, unless something is there.
fn touch(path: &Path) -> io::Result<()> {
    match fs::OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o644)
        .open(path)
    {
        Err(error) if error.kind() != io::ErrorKind::AlreadyExists => Err(error),
        _ => Ok(()),
    }
}

fn bind(source: &Path, target: &Path) -> io::Result<()> {
    mount(
        Some(source),
        target,
        None::<&str>,
        MsFlags::MS_BIND,
        None::<&str>,
    )
    .map_err(io::Error::from)
}

/// Make the bind at `target` read-only, adding `flags`.
fn read_only(target: &Path, flags: MsFlags) -> io::Result<()> {
    remount(target, MsFlags::MS_RDONLY | flags)
}

/// Set the flags of the mount at `target` to `flags`, clearing the others.
fn remount(target: &Path, flags: MsFlags) -> io::Result<()> {
    mount(
        None::<&str>,
        target,
        None::<&str>,
        MsFlags::MS_BIND | MsFlags::MS_REMOUNT | flags,
        None::<&str>,
    )
    .map_err(io::Error::from)
}

/// The flags of the overlays on a container's trees: `nodev`, and read-only with its root.
fn tree_flags(spec: &ContainerSpec) -> MsFlags {
    if spec.read_only_root {
        MsFlags::MS_NODEV | MsFlags::MS_RDONLY
    } else {
        MsFlags::MS_NODEV
    }
}

/// Say on the console, which the e2e prints when a test fails, that a Pod-form step is reached.
fn step(text: &str) {
    eprintln!("guest-agent: pod: {text}");
}

/// Name the failure with the step it came from, and say the step ended on the console, so the
/// last line is the last step that ended and the one after it is where a hang is.
fn at<T>(step_name: &str, result: io::Result<T>) -> io::Result<T> {
    match &result {
        Ok(_) => step(&format!("{step_name}: done")),
        Err(error) => step(&format!("{step_name}: failed: {error}")),
    }
    result.map_err(|error| io::Error::new(error.kind(), format!("{step_name}: {error}")))
}

impl LinuxPod {
    /// Give `dir` a project quota of `bytes`.
    fn quota(&self, dir: &Path, bytes: u64) -> io::Result<()> {
        let device = lock(&self.device)
            .clone()
            .ok_or_else(|| io::Error::other("the root disk is not mounted"))?;
        bound(&device, dir, bytes)
    }

    /// Mount the ext4 of the claim volume `name`, grown to its device, and give the directory that
    /// is the volume: writable for any user, since the image that wrote it last may have run as
    /// another, and of `fs_group` unless that is 0. What lies in it keeps its owner and mode.
    fn mount_claim(&self, name: &str, disk: &Uuid, fs_group: u32) -> io::Result<PathBuf> {
        let mounted = Path::new(CLAIMS).join(name);
        let device = find_block_device(Filesystem::Ext4, disk)?;
        mount_at(
            device.to_str(),
            &mounted,
            Some("ext4"),
            MsFlags::MS_NODEV,
            Some("errors=remount-ro"),
        )?;
        grow_claim(name, &device, &mounted)?;
        let volume = mounted.join(CLAIM_VOLUME);
        create_dir_if_absent(&volume)?;
        prepare_claim_top(&volume, fs_group)?;
        lock(&self.claims).push(File::open(&mounted)?);
        Ok(volume)
    }

    /// Assemble the root of `spec` at `root` over `image`, with its writable layer at `layer`.
    fn assemble(
        &self,
        spec: &ContainerSpec,
        image: &Path,
        root: &Path,
        layer: &Path,
        run: &Path,
    ) -> io::Result<()> {
        create_parents(root)?;
        create_parents(layer)?;
        if spec.writable_layer_bytes != 0 {
            at(
                "bound the writable layer",
                self.quota(layer, spec.writable_layer_bytes),
            )?;
        }
        let (upper, work) = (layer.join("upper"), layer.join("work"));
        for dir in [&upper, &work] {
            create_dir_if_absent(dir)?;
        }
        let options = format!(
            "lowerdir={},upperdir={},workdir={}",
            image.display(),
            upper.display(),
            work.display()
        );
        at(
            "overlay the root",
            mount_at(
                Some("overlay"),
                root,
                Some("overlay"),
                MsFlags::MS_NODEV,
                Some(&options),
            ),
        )?;
        at(
            "share the root",
            mount(
                None::<&str>,
                root,
                None::<&str>,
                MsFlags::MS_SHARED,
                None::<&str>,
            )
            .map_err(io::Error::from),
        )?;
        at(
            "overlay the trees",
            merge_at_boot(
                &Paths {
                    image: image.to_owned(),
                    disk: layer.to_owned(),
                    root: root.to_owned(),
                },
                MsFlags::MS_NODEV,
            ),
        )?;
        at("make /dev", device_tree(root))?;
        let sys = resolve_within(root, "/sys")?;
        create_parents(&sys)?;
        at("bind /sys", bind(Path::new("/sys"), &sys))?;
        at(
            "make /sys read-only",
            read_only(
                &sys,
                MsFlags::MS_NOSUID | MsFlags::MS_NODEV | MsFlags::MS_NOEXEC,
            ),
        )?;
        create_parents(&resolve_within(root, "/proc")?)?;
        at("bind /etc", self.bind_etc(root))?;
        at("bind the volumes", self.bind_volumes(spec, root))?;
        if !spec.files.is_empty() {
            at(
                "place the files",
                place_files_in(root, &run.join("files"), &spec.files),
            )?;
        }
        if spec.read_only_root {
            at(
                "make the root read-only",
                read_only(root, MsFlags::MS_NODEV),
            )?;
            // A tree the image has as a link or a file has no overlay of its own, and a link is
            // not followed out of the root.
            for tree in MERGED_TREES {
                let path = root.join(tree);
                if fs::symlink_metadata(&path).is_ok_and(|meta| meta.is_dir()) {
                    at(
                        "make the trees read-only",
                        read_only(&path, MsFlags::MS_NODEV),
                    )?;
                }
            }
        }
        Ok(())
    }

    /// Bind the agent's `/etc/hosts`, `/etc/hostname` and `/etc/resolv.conf` over the
    /// container's, where its root has an `/etc`.
    fn bind_etc(&self, root: &Path) -> io::Result<()> {
        if !fs::metadata(resolve_within(root, "/etc")?).is_ok_and(|meta| meta.is_dir()) {
            return Ok(());
        }
        for name in ETC_FILES {
            let source = Path::new("/etc").join(name);
            if !source.is_file() {
                continue;
            }
            let target = resolve_target(root, &format!("/etc/{name}"))?;
            touch(&target)?;
            if fs::symlink_metadata(&target)?.is_file() {
                bind(&source, &target)?;
            }
        }
        Ok(())
    }

    /// Bind each volume `spec` mounts at its path, its sub-path resolved within the volume.
    fn bind_volumes(&self, spec: &ContainerSpec, root: &Path) -> io::Result<()> {
        let volumes = lock(&self.volumes).clone();
        for mount in &spec.mounts {
            let (volume, image) = volumes.get(&mount.volume).ok_or_else(|| {
                io::Error::new(
                    io::ErrorKind::NotFound,
                    format!("no volume {}", mount.volume),
                )
            })?;
            let source = if mount.sub_path.is_empty() {
                volume.clone()
            } else {
                resolve_within(volume, &mount.sub_path)?
            };
            if !image {
                create_parents(&source)?;
            }
            // A sibling container may change the volume between the resolve and the bind; the
            // containers of one Pod are one tenant, so it reaches nothing outside the Pod.
            let target = resolve_target(root, &mount.path)?;
            create_parents(&target)?;
            bind(&source, &target)?;
            let flags = if mount.read_only || *image {
                MsFlags::MS_NODEV | MsFlags::MS_RDONLY
            } else {
                MsFlags::MS_NODEV
            };
            remount(&target, flags)?;
        }
        Ok(())
    }
}

/// Make the container's `/dev` a tmpfs of its own with the standard devices bound from the
/// guest's, the guest's pseudo-terminals and the Pod's `/dev/shm`.
fn device_tree(root: &Path) -> io::Result<()> {
    let dev = resolve_within(root, "/dev")?;
    mount_at(
        Some("tmpfs"),
        &dev,
        Some("tmpfs"),
        MsFlags::MS_NOSUID | MsFlags::MS_NODEV | MsFlags::MS_NOEXEC,
        Some("mode=0755"),
    )?;
    for name in DEVICES {
        let target = dev.join(name);
        touch(&target)?;
        bind(&Path::new("/dev").join(name), &target)?;
    }
    for (name, source) in [("pts", "/dev/pts"), ("shm", SHM)] {
        let target = dev.join(name);
        fs::create_dir(&target)?;
        bind(Path::new(source), &target)?;
    }
    // The agent names in it what a driver opens, also after the container was made.
    let named = Path::new("/dev").join(shared_memory::DIRECTORY);
    fs::create_dir_all(&named)?;
    let target = dev.join(shared_memory::DIRECTORY);
    fs::create_dir(&target)?;
    bind(&named, &target)?;
    read_only(&target, MsFlags::MS_NOSUID)?;
    for (name, target) in DEVICE_LINKS {
        std::os::unix::fs::symlink(target, dev.join(name))?;
    }
    Ok(())
}

/// A mount namespace of the container's own, a slave copy of the agent's, pivoted into `root`.
/// It is made on a thread of its own, which alone enters it and then ends.
fn mount_namespace(root: &Path) -> io::Result<OwnedFd> {
    let root = root.to_owned();
    std::thread::spawn(move || -> io::Result<OwnedFd> {
        unshare(CloneFlags::CLONE_FS | CloneFlags::CLONE_NEWNS)?;
        mount(
            None::<&str>,
            "/",
            None::<&str>,
            MsFlags::MS_REC | MsFlags::MS_SLAVE,
            None::<&str>,
        )?;
        let namespace = nix::fcntl::open(
            "/proc/thread-self/ns/mnt",
            OFlag::O_RDONLY | OFlag::O_CLOEXEC,
            Mode::empty(),
        )?;
        chdir(&root)?;
        pivot_root(".", ".")?;
        umount2(".", MntFlags::MNT_DETACH)?;
        chdir("/")?;
        Ok(namespace)
    })
    .join()
    .map_err(|_| io::Error::other("the thread making the mount namespace panicked"))?
}

impl Pod for LinuxPod {
    fn mount_root_disk(&self, device: &Path) -> io::Result<()> {
        step(&format!(
            "mount the root disk {} with prjquota",
            device.display()
        ));
        mount_at(
            device.to_str(),
            Path::new(DISK),
            Some("ext4"),
            MsFlags::MS_NODEV,
            Some("prjquota"),
        )?;
        *lock(&self.device) = Some(device.to_owned());
        step("mount the root disk: done");
        Ok(())
    }

    fn switch_root(&self) -> io::Result<()> {
        step("switch the root");
        mount_at(
            Some("tmpfs"),
            Path::new(NEW_ROOT),
            Some("tmpfs"),
            MsFlags::empty(),
            Some("mode=0755"),
        )?;
        let agent = Path::new(NEW_ROOT).join("run/mica");
        create_parents(&agent)?;
        fs::set_permissions(&agent, fs::Permissions::from_mode(0o700))?;
        let moves = [
            (
                DISK.to_owned(),
                DISK_IN_ROOT.trim_start_matches('/').to_owned(),
            ),
            ("/dev".into(), "dev".into()),
            ("/proc".into(), "proc".into()),
            ("/sys".into(), "sys".into()),
        ];
        for (from, to) in moves {
            let target = Path::new(NEW_ROOT).join(to);
            fs::create_dir_all(&target)?;
            mount(
                Some(from.as_str()),
                &target,
                None::<&str>,
                MsFlags::MS_MOVE,
                None::<&str>,
            )
            .map_err(io::Error::from)?;
        }
        free_initramfs(Path::new("/"))?;
        chdir(NEW_ROOT)?;
        mount(Some("."), "/", None::<&str>, MsFlags::MS_MOVE, None::<&str>)
            .map_err(io::Error::from)?;
        chroot(".")?;
        chdir("/")?;
        step("switch the root: done");
        Ok(())
    }

    fn prepare(
        &self,
        volumes: &[VolumeSpec],
        network: &NetworkConfig,
        share_process_namespace: bool,
    ) -> io::Result<()> {
        step("prepare the Pod");
        at(
            "mount cgroup v2",
            mount_at(
                Some("cgroup2"),
                Path::new(CGROUP),
                Some("cgroup2"),
                MsFlags::MS_NOSUID | MsFlags::MS_NODEV | MsFlags::MS_NOEXEC,
                None,
            ),
        )?;
        at(
            "enable the controllers",
            fs::write(
                Path::new(CGROUP).join("cgroup.subtree_control"),
                CONTROLLERS,
            ),
        )?;
        create_dir_if_absent(Path::new(POD_GROUP))?;
        at(
            "enable the pod group's controllers",
            fs::write(
                Path::new(POD_GROUP).join("cgroup.subtree_control"),
                CONTROLLERS,
            ),
        )?;
        at(
            "mount /dev/shm",
            mount_at(
                Some("shm"),
                Path::new(SHM),
                Some("tmpfs"),
                MsFlags::MS_NOSUID | MsFlags::MS_NODEV | MsFlags::MS_NOEXEC,
                Some(SHM_OPTIONS),
            ),
        )?;
        fs::create_dir_all("/etc")?;
        at("write /etc/hosts", self.write_hosts(network))?;
        at(
            "write /etc/hostname",
            fs::write("/etc/hostname", format!("{}\n", hostname()?)),
        )?;
        let mut made = HashMap::new();
        for volume in volumes {
            let dir = match volume.medium {
                Medium::Disk => {
                    let dir = Path::new(DISK_IN_ROOT).join("volumes").join(&volume.name);
                    create_parents(&dir)?;
                    fs::set_permissions(&dir, fs::Permissions::from_mode(0o777))?;
                    if volume.size_bytes != 0 {
                        at(
                            &format!("bound volume {}", volume.name),
                            self.quota(&dir, volume.size_bytes),
                        )?;
                    }
                    dir
                }
                Medium::Memory => {
                    let dir = Path::new(MEMORY_VOLUMES).join(&volume.name);
                    at(
                        &format!("mount volume {}", volume.name),
                        mount_at(
                            Some("tmpfs"),
                            &dir,
                            Some("tmpfs"),
                            MsFlags::MS_NODEV,
                            Some(&memory_volume_options(volume.size_bytes)),
                        ),
                    )?;
                    dir
                }
                Medium::Image(uuid) => {
                    let dir = Path::new(MEMORY_VOLUMES).join(&volume.name);
                    let device = find_block_device(Filesystem::Erofs, &uuid)?;
                    at(
                        &format!("mount volume {}", volume.name),
                        mount_at(
                            device.to_str(),
                            &dir,
                            Some("erofs"),
                            MsFlags::MS_RDONLY | MsFlags::MS_NODEV,
                            None,
                        ),
                    )?;
                    dir
                }
                Medium::Claim { disk, fs_group } => at(
                    &format!("mount volume {}", volume.name),
                    self.mount_claim(&volume.name, &disk, fs_group),
                )?,
            };
            let read_only = matches!(volume.medium, Medium::Image(_));
            made.insert(volume.name.clone(), (dir, read_only));
        }
        *lock(&self.volumes) = made;
        if share_process_namespace {
            let root = Path::new(REAPER_ROOT);
            create_dir_if_absent(root)?;
            fs::set_permissions(root, fs::Permissions::from_mode(0o555))?;
            let (_, namespace) = at(
                "start the reaper",
                start_reaper(Path::new("/proc/self/exe"), root, &[]),
            )?;
            *lock(&self.shared_pid_ns) = Some(namespace);
        }
        Ok(())
    }

    fn write_hosts(&self, network: &NetworkConfig) -> io::Result<()> {
        let path = Path::new("/etc/hosts");
        let now = Named::new(network, hostname()?);
        let mut named = lock(&self.named);
        let text = match &*named {
            Some(before) => now.follow(before, &String::from_utf8_lossy(&fs::read(path)?)),
            None => now.hosts(),
        };
        rewrite(path, &text)?;
        *named = Some(now);
        Ok(())
    }

    fn create(&self, spec: &ContainerSpec, image: &Path) -> io::Result<Arc<dyn Sandbox>> {
        step(&format!("create container {}", spec.name));
        let run = Path::new(CONTAINERS).join(&spec.name);
        let root = run.join("root");
        let layer = Path::new(DISK_IN_ROOT).join("containers").join(&spec.name);
        let group = Path::new(POD_GROUP).join(&spec.name);
        // A layer the root disk already holds is what an earlier boot kept; a create that fails
        // leaves it.
        let kept = layer.is_dir();
        let made = (|| {
            self.assemble(spec, image, &root, &layer, &run)?;
            step("make the cgroup");
            let procs = at("make the cgroup", make_group(&group, spec))?;
            step("make the mount namespace");
            let mount_ns = at("make the mount namespace", mount_namespace(&root))?;
            let shared = lock(&self.shared_pid_ns)
                .as_ref()
                .map(OwnedFd::try_clone)
                .transpose()?;
            Ok((procs, mount_ns, shared))
        })();
        let (procs, mount_ns, shared) = match made {
            Ok(made) => made,
            Err(error) => {
                let _ = remove(&run, &root, &layer, &group, kept);
                return Err(error);
            }
        };
        step(&format!("create container {}: done", spec.name));
        let keep = spec
            .capabilities
            .iter()
            .fold(0_u64, |mask, number| mask | (1_u64 << number));
        Ok(Arc::new(LinuxSandbox {
            run,
            root,
            layer,
            group,
            image: image.to_owned(),
            procs: OwnedFd::from(procs),
            mount_ns,
            shares_pid_ns: shared.is_some(),
            pid_ns: Mutex::new(shared),
            keep,
            no_new_privileges: spec.no_new_privileges,
            tree_flags: tree_flags(spec),
            generation: AtomicU64::new(0),
        }))
    }

    fn remove_layer(&self, name: &str) -> io::Result<()> {
        remove_layer_in(Path::new(DISK_IN_ROOT), name)
    }

    fn sync_claims(&self) -> io::Result<()> {
        for claim in &*lock(&self.claims) {
            nix::unistd::syncfs(claim)?;
        }
        Ok(())
    }

    #[expect(unsafe_code, reason = "FIFREEZE has no safe wrapper in a dependency")]
    fn freeze_claims(&self) -> io::Result<()> {
        for claim in &*lock(&self.claims) {
            // SAFETY: the descriptor is open for the call, and the request reads and writes
            // nothing through the pointer.
            match unsafe { freeze_fs(claim.as_raw_fd(), &mut 0) } {
                Ok(_) | Err(nix::errno::Errno::EBUSY) => {}
                Err(errno) => return Err(errno.into()),
            }
        }
        Ok(())
    }

    #[expect(unsafe_code, reason = "FITHAW has no safe wrapper in a dependency")]
    fn thaw_claims(&self) -> io::Result<()> {
        let mut thawed = Ok(());
        for claim in &*lock(&self.claims) {
            // SAFETY: as in `freeze_claims`.
            match unsafe { thaw_fs(claim.as_raw_fd(), &mut 0) } {
                Ok(_) | Err(nix::errno::Errno::EINVAL) => {}
                Err(errno) => thawed = Err(errno.into()),
            }
        }
        thawed
    }
}

/// Grow the ext4 of the claim volume `name` to its device. A filesystem that cannot grow is used at
/// the size it has, and one the kernel met an error in is used as it is, since the Pod would
/// otherwise not start again: the guest's console says so.
fn grow_claim(name: &str, device: &Path, mounted: &Path) -> io::Result<()> {
    let filesystem = at("read the filesystem", Ext4::of(device))?;
    if filesystem.damaged {
        eprintln!(
            "guest-agent: warning: the filesystem of claim volume {name} is marked with errors; it is used as it is, and does not grow, until e2fsck has repaired it with the Pod stopped"
        );
    }
    let size = File::open(device)?.seek(io::SeekFrom::End(0))?;
    if size / filesystem.block_bytes > filesystem.blocks
        && let Err(error) = grow_ext4(mounted, size)
    {
        eprintln!(
            "guest-agent: warning: the filesystem of claim volume {name} did not grow and keeps its {} bytes: {error}",
            filesystem.blocks * filesystem.block_bytes
        );
    }
    Ok(())
}

/// Make the top directory of a claim volume what every start of a Pod makes it. The mode is set
/// last: a change of group clears the setgid bit. The filesystem may have been made to mislead, so
/// a link in the directory's place is refused and not followed.
fn prepare_claim_top(volume: &Path, fs_group: u32) -> io::Result<()> {
    let top = at(
        "open the volume's directory",
        File::options()
            .read(true)
            .custom_flags((OFlag::O_DIRECTORY | OFlag::O_NOFOLLOW).bits())
            .open(volume),
    )?;
    let mode = if fs_group == 0 {
        0o777
    } else {
        std::os::unix::fs::fchown(&top, None, Some(fs_group))?;
        0o2777
    };
    top.set_permissions(fs::Permissions::from_mode(mode))
}

/// Remove the writable layer of the container `name` from the root disk mounted at `disk`.
fn remove_layer_in(disk: &Path, name: &str) -> io::Result<()> {
    match fs::remove_dir_all(disk.join("containers").join(name)) {
        Err(error) if error.kind() != io::ErrorKind::NotFound => Err(error),
        _ => Ok(()),
    }
}

/// Make the cgroup of `spec` at `group`, bounded as it asks, and open its `cgroup.procs`, which a
/// starting command joins by.
fn make_group(group: &Path, spec: &ContainerSpec) -> io::Result<File> {
    create_dir_if_absent(group)?;
    at(
        "set cpu.max",
        fs::write(group.join("cpu.max"), cpu_max(spec.cpu_millis)),
    )?;
    at(
        "set memory.max",
        fs::write(group.join("memory.max"), memory_max(spec.memory_bytes)),
    )?;
    // A memory kill ends the whole container, not one of its processes.
    at(
        "set memory.oom.group",
        fs::write(group.join("memory.oom.group"), "1"),
    )?;
    fs::OpenOptions::new()
        .write(true)
        .custom_flags(nix::libc::O_CLOEXEC)
        .open(group.join("cgroup.procs"))
}

/// Undo what a container's create made, as far as it got: its cgroup, its mounts, its run
/// directory and, unless `keep_layer`, its writable layer.
fn remove(run: &Path, root: &Path, layer: &Path, group: &Path, keep_layer: bool) -> io::Result<()> {
    let deadline = Instant::now() + EMPTY_WAIT;
    loop {
        match fs::remove_dir(group) {
            Ok(()) => break,
            Err(error) if error.kind() == io::ErrorKind::NotFound => break,
            // The cgroup still holds a process the kill has not ended yet.
            Err(_) if Instant::now() < deadline => std::thread::sleep(Duration::from_millis(10)),
            Err(error) => return Err(error),
        }
    }
    // The detach takes every mount under the root with it.
    for mounted in [root.to_owned(), run.join("files")] {
        match umount2(&mounted, MntFlags::MNT_DETACH) {
            Ok(()) | Err(nix::errno::Errno::EINVAL | nix::errno::Errno::ENOENT) => {}
            Err(errno) => return Err(errno.into()),
        }
        match fs::remove_dir(&mounted) {
            Err(error) if error.kind() != io::ErrorKind::NotFound => return Err(error),
            _ => {}
        }
    }
    match fs::remove_dir(run) {
        Err(error) if error.kind() != io::ErrorKind::NotFound => return Err(error),
        _ => {}
    }
    discard_layer(layer, keep_layer)
}

/// Remove the writable layer at `layer`, unless `keep_layer`.
fn discard_layer(layer: &Path, keep_layer: bool) -> io::Result<()> {
    if keep_layer {
        return Ok(());
    }
    match fs::remove_dir_all(layer) {
        Err(error) if error.kind() != io::ErrorKind::NotFound => Err(error),
        _ => Ok(()),
    }
}

/// One container on Linux.
struct LinuxSandbox {
    run: PathBuf,
    root: PathBuf,
    /// The writable layer on the root disk.
    layer: PathBuf,
    group: PathBuf,
    image: PathBuf,
    /// The cgroup's `cgroup.procs`, open for writing, which a starting command joins by.
    procs: OwnedFd,
    mount_ns: OwnedFd,
    /// Whether the container is in the Pod's one PID namespace.
    shares_pid_ns: bool,
    /// The PID namespace its commands start in: the Pod's when it shares one, otherwise its
    /// process's once that has started.
    pid_ns: Mutex<Option<OwnedFd>>,
    /// The capabilities kept, one bit per number.
    keep: u64,
    no_new_privileges: bool,
    /// The flags of the overlays on its trees.
    tree_flags: MsFlags,
    /// The last generation a merge used, which names its work directory.
    generation: AtomicU64,
}

impl Sandbox for LinuxSandbox {
    fn root(&self) -> &Path {
        &self.root
    }

    #[expect(
        unsafe_code,
        reason = "entering the namespace and the cgroup runs in the forked child before it execs"
    )]
    fn enter(&self, command: &mut std::process::Command, working_dir: &str, process: bool) {
        let (mount_ns, procs) = (self.mount_ns.as_raw_fd(), self.procs.as_raw_fd());
        let dir = CString::new(if working_dir.is_empty() {
            "/"
        } else {
            working_dir
        });
        let (keep, no_new_privileges) = (self.keep, self.no_new_privileges);
        // SAFETY: the closure runs in the forked child before it execs, and only makes system
        // calls on values made before the fork: it allocates nothing and takes no lock. The two
        // descriptors are the sandbox's, which the exec table holding this command keeps open.
        unsafe {
            command.pre_exec(move || {
                let dir = dir
                    .as_ref()
                    .map_err(|_| io::Error::from_raw_os_error(nix::libc::EINVAL))?;
                // The console is opened before the mount namespace is entered, which has no
                // /dev/console, and says what the forked child has reached; the write allocates
                // nothing.
                let console = nix::fcntl::open(
                    c"/dev/console",
                    OFlag::O_WRONLY | OFlag::O_CLOEXEC,
                    Mode::empty(),
                )
                .ok();
                let say = |text: &[u8]| {
                    if let Some(console) = &console {
                        let _ = nix::unistd::write(console, text);
                    }
                };
                say(b"guest-agent: pod: child: enter the mount namespace\n");
                // SAFETY: the descriptor is open, as above.
                let namespace = BorrowedFd::borrow_raw(mount_ns);
                setns(namespace, CloneFlags::CLONE_NEWNS)?;
                say(b"guest-agent: pod: child: mount namespace entered\n");
                if process {
                    // The container's process mounts the `/proc` that shows its PID namespace,
                    // with what would reach the guest's kernel read-only or covered.
                    let hidden = MsFlags::MS_NOSUID | MsFlags::MS_NODEV | MsFlags::MS_NOEXEC;
                    mount(Some("proc"), "/proc", Some("proc"), hidden, None::<&str>)?;
                    // A path the kernel's configuration leaves out is not there to cover.
                    for path in PROC_READ_ONLY {
                        match mount(
                            Some(path),
                            path,
                            None::<&str>,
                            MsFlags::MS_BIND,
                            None::<&str>,
                        ) {
                            Err(nix::errno::Errno::ENOENT) => continue,
                            bound => bound?,
                        }
                        mount(
                            None::<&str>,
                            path,
                            None::<&str>,
                            MsFlags::MS_BIND | MsFlags::MS_REMOUNT | MsFlags::MS_RDONLY | hidden,
                            None::<&str>,
                        )?;
                    }
                    match mount(
                        Some("/dev/null"),
                        PROC_MASKED,
                        None::<&str>,
                        MsFlags::MS_BIND,
                        None::<&str>,
                    ) {
                        Err(nix::errno::Errno::ENOENT) => {}
                        covered => covered?,
                    }
                }
                say(b"guest-agent: pod: child: /proc mounted\n");
                chdir(dir.as_c_str())?;
                say(b"guest-agent: pod: child: join the cgroup\n");
                // SAFETY: the descriptor is open, as above.
                nix::unistd::write(BorrowedFd::borrow_raw(procs), b"0")?;
                say(b"guest-agent: pod: child: cgroup joined\n");
                for number in 0..64_u64 {
                    if keep & (1 << number) == 0 {
                        // A number above the kernel's last capability fails, and drops nothing
                        // there is to drop.
                        nix::libc::prctl(nix::libc::PR_CAPBSET_DROP, number, 0, 0, 0);
                    }
                }
                if no_new_privileges {
                    nix::sys::prctl::set_no_new_privs()?;
                }
                say(b"guest-agent: pod: child: exec\n");
                Ok(())
            });
        }
    }

    fn spawn(
        &self,
        command: &mut tokio::process::Command,
        process: bool,
    ) -> io::Result<tokio::process::Child> {
        step("spawn the container's command");
        let runtime = tokio::runtime::Handle::try_current().map_err(io::Error::other)?;
        let mut held = lock(&self.pid_ns);
        let pid_ns = &mut *held;
        let new_namespace = process && !self.shares_pid_ns;
        // The thread's namespace for its children changes, and the thread ends with the spawn.
        std::thread::scope(|scope| {
            scope
                .spawn(|| {
                    let _entered = runtime.enter();
                    match (new_namespace, pid_ns.as_ref()) {
                        (true, _) => unshare(CloneFlags::CLONE_NEWPID)?,
                        (false, Some(namespace)) => setns(namespace, CloneFlags::CLONE_NEWPID)?,
                        (false, None) => {
                            return Err(io::Error::other(
                                "the container's process has not started",
                            ));
                        }
                    }
                    step("spawn: fork and exec");
                    let child = command.spawn()?;
                    step("spawn: exec done");
                    if new_namespace && let Some(pid) = child.id() {
                        *pid_ns = Some(nix::fcntl::open(
                            Path::new("/proc")
                                .join(pid.to_string())
                                .join("ns/pid")
                                .as_path(),
                            OFlag::O_RDONLY | OFlag::O_CLOEXEC,
                            Mode::empty(),
                        )?);
                    }
                    Ok(child)
                })
                .join()
                .map_err(|_| io::Error::other("the thread spawning the command panicked"))?
        })
    }

    fn kill(&self) -> io::Result<()> {
        fs::write(self.group.join("cgroup.kill"), "1")
    }

    fn merge(&self, tree: &str, lowers: &[PathBuf]) -> io::Result<()> {
        let generation = self.generation.fetch_add(1, Ordering::SeqCst) + 1;
        // The new overlay is mounted on the tree, over the one there, so the mount reaches the
        // container's namespace as the agent's mounts under its root do.
        merge_tree(
            &Paths {
                image: self.image.clone(),
                disk: self.layer.clone(),
                root: self.root.clone(),
            },
            tree,
            lowers,
            generation,
            false,
            self.tree_flags,
        )
    }

    fn delete(&self) -> io::Result<()> {
        // Whatever still runs in the cgroup ends first.
        match self.kill() {
            Err(error) if error.kind() != io::ErrorKind::NotFound => return Err(error),
            _ => {}
        }
        remove(&self.run, &self.root, &self.layer, &self.group, false)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn layer_with_a_file(disk: &Path) -> PathBuf {
        let layer = disk.join("containers/web");
        fs::create_dir_all(layer.join("upper")).unwrap();
        fs::write(layer.join("upper/kept"), "written").unwrap();
        layer
    }

    #[test]
    fn a_claims_top_is_open_to_any_user_and_what_lies_in_it_is_left() {
        let dir = tempfile::tempdir().unwrap();
        let kept = dir.path().join("kept");
        fs::write(&kept, "written").unwrap();
        fs::set_permissions(&kept, fs::Permissions::from_mode(0o640)).unwrap();
        fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o700)).unwrap();
        let mode = |path: &Path| fs::metadata(path).unwrap().mode() & 0o7777;

        prepare_claim_top(dir.path(), 0).unwrap();
        assert_eq!(mode(dir.path()), 0o777);
        let own = nix::unistd::getgid().as_raw();
        prepare_claim_top(dir.path(), own).unwrap();
        assert_eq!(mode(dir.path()), if own == 0 { 0o777 } else { 0o2777 });
        assert_eq!(mode(&kept), 0o640);
        prepare_claim_top(dir.path(), 0).unwrap();
        assert_eq!(mode(dir.path()), 0o777);
    }

    #[test]
    fn a_link_in_the_place_of_a_claims_top_is_refused_and_what_it_names_is_left() {
        let dir = tempfile::tempdir().unwrap();
        let (elsewhere, volume) = (dir.path().join("elsewhere"), dir.path().join("volume"));
        fs::create_dir(&elsewhere).unwrap();
        fs::set_permissions(&elsewhere, fs::Permissions::from_mode(0o700)).unwrap();
        std::os::unix::fs::symlink(&elsewhere, &volume).unwrap();
        assert!(prepare_claim_top(&volume, 0).is_err());
        assert_eq!(fs::metadata(&elsewhere).unwrap().mode() & 0o7777, 0o700);
    }

    #[test]
    fn an_undo_that_keeps_the_layer_leaves_what_it_holds() {
        let disk = tempfile::tempdir().unwrap();
        let layer = layer_with_a_file(disk.path());
        discard_layer(&layer, true).unwrap();
        assert_eq!(
            fs::read_to_string(layer.join("upper/kept")).unwrap(),
            "written"
        );
    }

    #[test]
    fn an_undo_that_does_not_keep_the_layer_removes_it() {
        let disk = tempfile::tempdir().unwrap();
        let layer = layer_with_a_file(disk.path());
        discard_layer(&layer, false).unwrap();
        assert!(!layer.exists());
        discard_layer(&layer, false).unwrap();
    }

    #[test]
    fn removing_the_layer_of_a_name_removes_that_layer_alone() {
        let disk = tempfile::tempdir().unwrap();
        let layer = layer_with_a_file(disk.path());
        let other = disk.path().join("containers/api");
        fs::create_dir_all(&other).unwrap();
        remove_layer_in(disk.path(), "web").unwrap();
        assert!(!layer.exists());
        assert!(other.exists());
        remove_layer_in(disk.path(), "web").unwrap();
    }

    #[test]
    fn a_cpu_bound_is_a_quota_of_the_period() {
        assert_eq!(cpu_max(0), "max 100000");
        assert_eq!(cpu_max(500), "50000 100000");
        assert_eq!(cpu_max(2000), "200000 100000");
        // The kernel takes no quota under 1 ms.
        assert_eq!(cpu_max(1), "1000 100000");
    }

    #[test]
    fn no_memory_bound_is_max() {
        assert_eq!(memory_max(0), "max");
        assert_eq!(memory_max(64 << 20), "67108864");
    }

    #[test]
    fn a_memory_volume_without_a_bound_takes_half_the_memory() {
        assert_eq!(memory_volume_options(0), "mode=1777,size=50%");
        assert_eq!(memory_volume_options(4096), "mode=1777,size=4096");
    }

    fn named(ipv4: Option<&str>, ipv6: Option<&str>, hostname: &str) -> Named {
        Named {
            addresses: [ipv4, ipv6].map(|address| address.map(|text| text.parse().unwrap())),
            hostname: hostname.into(),
        }
    }

    const LOOPBACK: &str = "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n";

    #[test]
    fn hosts_names_the_hostname_at_each_address() {
        assert_eq!(
            named(Some("10.0.0.2"), Some("fd00::2"), "pod").hosts(),
            format!("{LOOPBACK}10.0.0.2\tpod\nfd00::2\tpod\n")
        );
    }

    #[test]
    fn a_new_address_and_hostname_change_their_own_lines_of_hosts_alone() {
        let first = named(Some("10.0.0.2"), None, "first");
        let copy = named(Some("10.0.0.20"), None, "copy");
        let added = "10.0.0.2 first db # mine\n10.0.0.21\tfirst-friend\n# 10.0.0.2 first\n";
        assert_eq!(
            copy.follow(&first, &format!("{}{added}", first.hosts())),
            format!(
                "{}10.0.0.20\tcopy db # mine\n10.0.0.21\tfirst-friend\n# 10.0.0.2 first\n",
                copy.hosts()
            )
        );
        assert_eq!(
            copy.follow(&first, LOOPBACK),
            copy.hosts(),
            "a line taken out comes back"
        );
        let both = named(Some("10.0.0.20"), Some("fd00::2"), "copy");
        assert_eq!(both.follow(&copy, &copy.hosts()), both.hosts());
        assert_eq!(copy.follow(&both, &both.hosts()), copy.hosts());
    }

    /// Tests that need root, as the agent is in the guest. A caller that is not root runs the
    /// test again under passwordless sudo, which the GitHub-hosted runner provides, and where that
    /// is not there the test fails: it does not skip.
    mod real_kernel {
        use super::*;
        use crate::description::Addressing;
        use crate::system::Medium;
        use crate::v1alpha1 as proto;
        use nix::unistd::Pid;
        use std::io::Write;
        use std::os::unix::process::ExitStatusExt;
        use std::process::Command;

        /// Whether the caller is root and so goes on. Otherwise it runs the test `name` alone
        /// under sudo, requires that to have passed, and reports that the caller is done.
        fn root_or_rerun(name: &str) -> io::Result<bool> {
            // The owner of /proc/self is the user the process runs as.
            if fs::metadata("/proc/self")?.uid() == 0 {
                return Ok(true);
            }
            let path = module_path!().split_once("::").map_or("", |(_, rest)| rest);
            let full = format!("{path}::{name}");
            let out = Command::new("sudo")
                .arg("-n")
                .arg(std::env::current_exe()?)
                .args(["--exact", &full, "--test-threads=1", "--nocapture"])
                .output()?;
            let text = format!(
                "{}{}",
                String::from_utf8_lossy(&out.stdout),
                String::from_utf8_lossy(&out.stderr)
            );
            assert!(
                out.status.success() && text.contains("1 passed"),
                "this test needs root or passwordless sudo, and the run as root did not pass: {text}"
            );
            Ok(false)
        }

        /// Give the calling thread a mount namespace of its own, every mount in it private, so
        /// what the test mounts ends with it and reaches no other namespace.
        fn private_namespace() -> io::Result<()> {
            unshare(CloneFlags::CLONE_NEWNS)?;
            mount(
                None::<&str>,
                "/",
                None::<&str>,
                MsFlags::MS_REC | MsFlags::MS_PRIVATE,
                None::<&str>,
            )?;
            Ok(())
        }

        fn spec(request: proto::CreateContainerRequest, volumes: &[VolumeSpec]) -> ContainerSpec {
            ContainerSpec::parse(
                proto::CreateContainerRequest {
                    name: "app".into(),
                    image_uuid: "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0".into(),
                    command: vec!["/bin/sh".into()],
                    ..request
                },
                volumes,
            )
            .unwrap()
        }

        /// The guest has no device cgroup and a container's root keeps `CAP_MKNOD`, as the test
        /// does: a node it makes for any device, the root disk's included, opens on none of the
        /// mounts it can write to.
        #[test]
        fn a_device_node_made_in_a_containers_mounts_does_not_open() -> io::Result<()> {
            if !root_or_rerun("a_device_node_made_in_a_containers_mounts_does_not_open")? {
                return Ok(());
            }
            private_namespace()?;
            // The Pod's `/dev/shm`, which the boot makes, on a `/run` of the test's own.
            mount(
                Some("tmpfs"),
                "/run",
                Some("tmpfs"),
                MsFlags::empty(),
                None::<&str>,
            )?;
            create_parents(Path::new(SHM))?;
            let dir = tempfile::tempdir()?;
            // A tmpfs that is not `nodev` itself, whatever the host's temporary directory is.
            mount(
                Some("tmpfs"),
                dir.path(),
                Some("tmpfs"),
                MsFlags::empty(),
                None::<&str>,
            )?;
            let at = |path: &str| dir.path().join(path);
            fs::create_dir_all(at("image/usr/bin"))?;
            fs::create_dir_all(at("volume"))?;
            let pod = LinuxPod::default();
            lock(&pod.volumes).insert("data".into(), (at("volume"), false));
            let volumes = [VolumeSpec {
                name: "data".into(),
                medium: Medium::Disk,
                size_bytes: 0,
            }];
            let spec = spec(
                proto::CreateContainerRequest {
                    mounts: vec![proto::VolumeMount {
                        volume: "data".into(),
                        path: "/data".into(),
                        ..Default::default()
                    }],
                    ..Default::default()
                },
                &volumes,
            );
            let root = at("run/root");

            pod.assemble(
                &spec,
                &at("image"),
                &root,
                &at("disk/containers/app"),
                &at("run"),
            )?;

            // The standard devices are binds of the guest's, and open.
            File::open(root.join("dev/null"))?;
            // What the agent names for a driver is seen and not changed.
            let named = File::create(root.join("dev/mica/made"));
            assert_eq!(
                named.err().and_then(|error| error.raw_os_error()),
                Some(nix::libc::EROFS)
            );
            // Every mount is tried before the assertion, so that a failure names each that opens.
            let mut opened = Vec::new();
            for place in ["", "dev", "data", "usr"] {
                let node = root.join(place).join("made-null");
                nix::sys::stat::mknod(
                    &node,
                    nix::sys::stat::SFlag::S_IFCHR,
                    Mode::from_bits_truncate(0o666),
                    nix::sys::stat::makedev(1, 3),
                )?;
                let refused = File::open(&node)
                    .err()
                    .and_then(|error| error.raw_os_error());
                if refused != Some(nix::libc::EACCES) {
                    opened.push((place, refused));
                }
            }
            assert_eq!(opened, [], "these mounts open a device node made in them");
            umount2(dir.path(), MntFlags::MNT_DETACH)?;
            Ok(())
        }

        /// A container that ran before a restore reads the new names in the files bound over its
        /// `/etc`, beside what a person wrote there, and has the new machine ID, but one its Pod
        /// mounted there or a read-only root keeps what it has.
        #[test]
        fn a_running_containers_etc_follows_a_new_identity() -> io::Result<()> {
            if !root_or_rerun("a_running_containers_etc_follows_a_new_identity")? {
                return Ok(());
            }
            private_namespace()?;
            let dir = tempfile::tempdir()?;
            for of_the_tests_own in [Path::new("/run"), Path::new("/etc"), dir.path()] {
                mount(
                    Some("tmpfs"),
                    of_the_tests_own,
                    Some("tmpfs"),
                    MsFlags::empty(),
                    None::<&str>,
                )?;
            }
            create_parents(Path::new(SHM))?;
            for name in ETC_FILES {
                fs::write(Path::new("/etc").join(name), "the first computer's\n")?;
            }
            fs::create_dir_all(dir.path().join("image/etc"))?;
            fs::write(dir.path().join("image/etc/machine-id"), "the image's\n")?;
            fs::write(dir.path().join("given"), "the Pod's\n")?;
            let assembled = |name: &str, read_only_root: bool| {
                let spec = spec(
                    proto::CreateContainerRequest {
                        read_only_root,
                        ..Default::default()
                    },
                    &[],
                );
                let at = dir.path().join(name);
                let root = at.join("root");
                let image = dir.path().join("image");
                LinuxPod::default()
                    .assemble(&spec, &image, &root, &at.join("layer"), &at)
                    .map(|()| root)
            };
            let (plain, mounted) = (assembled("plain", false)?, assembled("mounted", false)?);
            let read_only = assembled("read-only", true)?;
            bind(&dir.path().join("given"), &mounted.join("etc/machine-id"))?;

            for name in ETC_FILES {
                rewrite(&Path::new("/etc").join(name), "the copy's\n")?;
                assert_eq!(
                    fs::read_to_string(plain.join("etc").join(name))?,
                    "the copy's\n"
                );
            }
            let pod = LinuxPod::default();
            let at = |address: &str| NetworkConfig {
                ipv4: Some(Addressing {
                    address: address.parse().unwrap(),
                    prefix_len: 24,
                    gateway: "10.0.0.1".parse().unwrap(),
                }),
                ipv6: None,
                resolvers: Vec::new(),
            };
            pod.write_hosts(&at("10.0.0.2"))?;
            let hosts = plain.join("etc/hosts");
            let added = b"10.0.0.9\tof-a-person \xff\n";
            File::options()
                .append(true)
                .open(&hosts)?
                .write_all(added)?;
            pod.write_hosts(&at("10.0.0.20"))?;
            let text = String::from_utf8_lossy(&fs::read(&hosts)?).into_owned();
            assert!(
                text.contains(&format!("\n10.0.0.20\t{}\n", hostname()?)),
                "{text}"
            );
            assert!(!text.contains("10.0.0.2\t"), "{text}");
            assert!(text.contains("\n10.0.0.9\tof-a-person"), "{text}");
            for (root, now) in [
                (&plain, "0123\n"),
                (&mounted, "the Pod's\n"),
                (&read_only, "the image's\n"),
            ] {
                crate::restore::take_machine_id(root, "0123")?;
                assert_eq!(fs::read_to_string(root.join("etc/machine-id"))?, now);
                assert!(!root.join("etc/machine-id.mica-new").exists());
            }
            umount2(dir.path(), MntFlags::MNT_DETACH)?;
            Ok(())
        }

        /// The process ID of `pid` in the innermost of its PID namespaces, and its parent's.
        fn inner_pid_and_parent(pid: u32) -> io::Result<(u32, u32)> {
            let status = fs::read_to_string(format!("/proc/{pid}/status"))?;
            let field = |name: &str| {
                status
                    .lines()
                    .find_map(|line| line.strip_prefix(name))
                    .and_then(|value| value.split_whitespace().last())
                    .and_then(|value| value.parse().ok())
                    .ok_or_else(|| io::Error::other(format!("no {name} in {status}")))
            };
            Ok((field("NSpid:")?, field("PPid:")?))
        }

        /// With `shareProcessNamespace` a container's process and its execs start in the Pod's
        /// one PID namespace, whose PID 1 is the reaper, and the reaper reaps what they orphan.
        #[tokio::test]
        async fn a_shared_process_namespace_has_the_reaper_as_pid_1() -> io::Result<()> {
            if !root_or_rerun("a_shared_process_namespace_has_the_reaper_as_pid_1")? {
                return Ok(());
            }
            let empty = tempfile::tempdir()?;
            let (reaper, namespace) = start_reaper(
                Path::new("/proc/self/exe"),
                empty.path(),
                &["--exact", REAPER_TEST, "--test-threads=1"],
            )?;
            let _reaper = Reaper(reaper);
            let reaper_pid = u32::try_from(reaper.as_raw()).map_err(io::Error::other)?;
            let null = || File::open("/dev/null").map(OwnedFd::from);
            let sandbox = LinuxSandbox {
                run: PathBuf::new(),
                root: PathBuf::new(),
                layer: PathBuf::new(),
                group: PathBuf::new(),
                image: PathBuf::new(),
                procs: null()?,
                mount_ns: null()?,
                shares_pid_ns: true,
                pid_ns: Mutex::new(Some(namespace.try_clone()?)),
                keep: u64::MAX,
                no_new_privileges: false,
                tree_flags: MsFlags::empty(),
                generation: AtomicU64::new(0),
            };
            let shared = fs::read_link(format!("/proc/{reaper_pid}/ns/pid"))?;
            assert_eq!(inner_pid_and_parent(reaper_pid)?.0, 1);

            // The process leaves a child behind as it ends; an exec starts after it.
            let mut process = tokio::process::Command::new("sh");
            process
                .args(["-c", "sleep 30 >/dev/null & echo $!"])
                .stdout(std::process::Stdio::piped());
            let ended = sandbox
                .spawn(&mut process, true)?
                .wait_with_output()
                .await?;
            let mut exec = tokio::process::Command::new("sleep");
            exec.arg("30");
            let mut exec = sandbox.spawn(&mut exec, false)?;

            let exec_pid = exec.id().ok_or_else(|| io::Error::other("no exec pid"))?;
            assert_eq!(fs::read_link(format!("/proc/{exec_pid}/ns/pid"))?, shared);
            assert_ne!(inner_pid_and_parent(exec_pid)?.0, 1);
            let orphan: u32 = String::from_utf8_lossy(&ended.stdout)
                .trim()
                .parse()
                .map_err(io::Error::other)?;
            let mut found = None;
            for entry in fs::read_dir("/proc")? {
                let Ok(pid) = entry?.file_name().to_string_lossy().parse::<u32>() else {
                    continue;
                };
                if fs::read_link(format!("/proc/{pid}/ns/pid")).ok().as_ref() == Some(&shared)
                    && inner_pid_and_parent(pid).is_ok_and(|(inner, _)| inner == orphan)
                {
                    found = Some(pid);
                }
            }
            let orphan = found.ok_or_else(|| io::Error::other("the orphan is not found"))?;
            assert_eq!(inner_pid_and_parent(orphan)?.1, reaper_pid);
            // The reaper reaps it once it ends: no zombie stays.
            let orphan_pid = Pid::from_raw(i32::try_from(orphan).map_err(io::Error::other)?);
            nix::sys::signal::kill(orphan_pid, nix::sys::signal::Signal::SIGKILL)?;
            let deadline = Instant::now() + Duration::from_secs(5);
            while Path::new(&format!("/proc/{orphan}")).exists() {
                assert!(Instant::now() < deadline, "the orphan was not reaped");
                std::thread::sleep(Duration::from_millis(50));
            }

            exec.kill().await?;
            Ok(())
        }

        /// The test binary run as the reaper: `start_reaper` runs it again with this test alone,
        /// under the reaper's name. Run otherwise, it does nothing.
        const REAPER_TEST: &str = "pod::tests::real_kernel::reaper_mode";

        #[test]
        fn reaper_mode() {
            if std::env::args_os()
                .next()
                .is_some_and(|name| name == crate::reaper::REAPER)
            {
                crate::reaper::run_reaper();
            }
        }

        /// The reaper a test started, which ends with it, its namespace's processes with it. It
        /// is not waited for: as it ends, the kernel waits for the test's own children in its
        /// namespace to be reaped, which a test that failed before reaping them never does.
        struct Reaper(Pid);

        impl Drop for Reaper {
            fn drop(&mut self) {
                let _ = nix::sys::signal::kill(self.0, nix::sys::signal::Signal::SIGKILL);
            }
        }

        /// A container that passes its memory bound is ended by `SIGKILL`, which its exit
        /// record reports as the signal, 137 to the kubelet (ADR 0193 item 6).
        #[test]
        #[expect(
            unsafe_code,
            reason = "joining the cgroup runs in the forked child before it execs"
        )]
        fn a_container_past_its_memory_bound_is_killed() -> io::Result<()> {
            if !root_or_rerun("a_container_past_its_memory_bound_is_killed")? {
                return Ok(());
            }
            let parent = Path::new(CGROUP).join(format!("mica-test-oom-{}", std::process::id()));
            fs::create_dir(&parent)?;
            let result = (|| -> io::Result<std::process::ExitStatus> {
                fs::write(parent.join("cgroup.subtree_control"), CONTROLLERS)?;
                let spec = spec(
                    proto::CreateContainerRequest {
                        memory_bytes: 32 << 20,
                        ..Default::default()
                    },
                    &[],
                );
                let procs = make_group(&parent.join("app"), &spec)?;
                // A host with swap would page the process out rather than kill it.
                let swap = parent.join("app/memory.swap.max");
                if swap.exists() {
                    fs::write(swap, "0")?;
                }
                let fd = procs.as_raw_fd();
                let mut command = Command::new("sh");
                // The address-space limit ends a shell no cgroup bounds with an exit of its own,
                // before the host's OOM killer could end it with the signal asserted below.
                command.args([
                    "-c",
                    "ulimit -v 1048576; x=aaaaaaaa; while :; do x=$x$x; done",
                ]);
                // SAFETY: the closure makes one system call on a descriptor open through the
                // spawn, and allocates nothing.
                unsafe {
                    command.pre_exec(move || {
                        nix::unistd::write(BorrowedFd::borrow_raw(fd), b"0")?;
                        Ok(())
                    });
                }
                command.status()
            })();
            let _ = fs::remove_dir(parent.join("app"));
            let _ = fs::remove_dir(&parent);
            assert_eq!(result?.signal(), Some(nix::libc::SIGKILL));
            Ok(())
        }
    }
}
