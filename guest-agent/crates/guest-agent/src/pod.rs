//! The kernel side of a Pod-form guest on Linux (ADR 0193 items 2, 3 and 7.1): a tmpfs of the
//! agent's own as the root, cgroup v2 with a group per container, ext4 project quotas, the Pod's
//! volumes, and each container's root, mount namespace and PID namespace.
//!
//! A container's root is assembled in the agent's mount namespace under
//! `/run/mvmd/containers/<name>/root`, a shared mount, so what the agent mounts there later (a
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
use std::io;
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
use nix::unistd::{ForkResult, Pid, chdir, chroot, fork, pivot_root};

use crate::containers::ContainerSpec;
use crate::description::NetworkConfig;
use crate::exec::lock;
use crate::layers::{DISK_IN_ROOT, Paths, merge_at_boot, merge_tree};
use crate::mounts::{
    create_dir_if_absent, create_parents, find_block_device, free_initramfs, mount_at,
    place_files_in, resolve_target, resolve_within,
};
use crate::system::{MERGED_TREES, Medium, Pod, Sandbox, VolumeSpec};
use crate::uuid::Filesystem;

/// Where the root disk is mounted before the switch, and the tmpfs that becomes the root.
const DISK: &str = "/mnt/disk";
const NEW_ROOT: &str = "/mnt/root";
/// Where each container's root, files and run state are, by its name.
const CONTAINERS: &str = "/run/mvmd/containers";
/// Where a memory or an image volume is mounted, by its name.
const MEMORY_VOLUMES: &str = "/run/mvmd/volumes";
/// The reaper's root: an empty directory no one may write to.
const REAPER_ROOT: &str = "/run/mvmd/reaper";
/// The Pod's one `/dev/shm`.
const SHM: &str = "/run/mvmd/shm";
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
}

/// The text of `/etc/hosts`: the loopback names, and `hostname` at each address of the Machine.
fn hosts(network: &NetworkConfig, hostname: &str) -> String {
    let mut text =
        String::from("127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n");
    if let Some(ipv4) = &network.ipv4 {
        text.push_str(&format!("{}\t{hostname}\n", ipv4.address));
    }
    if let Some(ipv6) = &network.ipv6 {
        text.push_str(&format!("{}\t{hostname}\n", ipv6.address));
    }
    text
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

/// Name the failure with the step it came from.
fn at<T>(step: &str, result: io::Result<T>) -> io::Result<T> {
    result.map_err(|error| io::Error::new(error.kind(), format!("{step}: {error}")))
}

impl LinuxPod {
    /// Give `dir` a project quota of `bytes`.
    fn quota(&self, dir: &Path, bytes: u64) -> io::Result<()> {
        let device = lock(&self.device)
            .clone()
            .ok_or_else(|| io::Error::other("the root disk is not mounted"))?;
        bound(&device, dir, bytes)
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
        mount_at(
            device.to_str(),
            Path::new(DISK),
            Some("ext4"),
            MsFlags::MS_NODEV,
            Some("prjquota"),
        )?;
        *lock(&self.device) = Some(device.to_owned());
        Ok(())
    }

    fn switch_root(&self) -> io::Result<()> {
        mount_at(
            Some("tmpfs"),
            Path::new(NEW_ROOT),
            Some("tmpfs"),
            MsFlags::empty(),
            Some("mode=0755"),
        )?;
        let agent = Path::new(NEW_ROOT).join("run/mvmd");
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
        Ok(())
    }

    fn prepare(
        &self,
        volumes: &[VolumeSpec],
        network: &NetworkConfig,
        share_process_namespace: bool,
    ) -> io::Result<()> {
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
        let hostname = nix::unistd::gethostname()?.to_string_lossy().into_owned();
        fs::create_dir_all("/etc")?;
        at(
            "write /etc/hosts",
            fs::write("/etc/hosts", hosts(network, &hostname)),
        )?;
        at(
            "write /etc/hostname",
            fs::write("/etc/hostname", format!("{hostname}\n")),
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
            };
            let read_only = matches!(volume.medium, Medium::Image(_));
            made.insert(volume.name.clone(), (dir, read_only));
        }
        *lock(&self.volumes) = made;
        if share_process_namespace {
            let root = Path::new(REAPER_ROOT);
            create_dir_if_absent(root)?;
            fs::set_permissions(root, fs::Permissions::from_mode(0o555))?;
            let (_, namespace) = at("start the reaper", start_reaper(root))?;
            *lock(&self.shared_pid_ns) = Some(namespace);
        }
        Ok(())
    }

    fn create(&self, spec: &ContainerSpec, image: &Path) -> io::Result<Arc<dyn Sandbox>> {
        let run = Path::new(CONTAINERS).join(&spec.name);
        let root = run.join("root");
        let layer = Path::new(DISK_IN_ROOT).join("containers").join(&spec.name);
        let group = Path::new(POD_GROUP).join(&spec.name);
        let made = (|| {
            self.assemble(spec, image, &root, &layer, &run)?;
            let procs = make_group(&group, spec)?;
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
                let _ = remove(&run, &root, &layer, &group);
                return Err(error);
            }
        };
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

/// Start the reaper, PID 1 of a new PID namespace that the Pod's containers share, with `root`,
/// an empty directory, as its root, and answer its process ID and that namespace.
///
/// It is a fork of the agent that never execs and keeps nothing a process of its namespace could
/// use: it closes every descriptor, takes the default action for every signal, so as PID 1 no
/// process in its namespace can signal it, moves into `root`, drops every capability, sets
/// `no_new_privs`, becomes `nobody` and is not dumpable, so a process without `CAP_SYS_PTRACE`
/// reaches neither its root nor its memory. It then reaps whatever its namespace orphans until the
/// guest ends, and ends at once where a step fails.
#[expect(
    unsafe_code,
    reason = "the reaper is a fork of the threaded agent, which may only make system calls"
)]
fn start_reaper(root: &Path) -> io::Result<(Pid, OwnedFd)> {
    let root = CString::new(root.as_os_str().as_bytes())?;
    // The thread's namespace for its children changes, and the thread ends with the fork.
    std::thread::spawn(move || -> io::Result<(Pid, OwnedFd)> {
        unshare(CloneFlags::CLONE_NEWPID)?;
        // SAFETY: the child makes only system calls on values made before the fork, and never
        // returns: it allocates nothing, takes no lock and runs no destructor.
        match unsafe { fork() }? {
            ForkResult::Child => reap(&root),
            ForkResult::Parent { child } => {
                let namespace = nix::fcntl::open(
                    Path::new("/proc")
                        .join(child.to_string())
                        .join("ns/pid")
                        .as_path(),
                    OFlag::O_RDONLY | OFlag::O_CLOEXEC,
                    Mode::empty(),
                )?;
                Ok((child, namespace))
            }
        }
    })
    .join()
    .map_err(|_| io::Error::other("the thread starting the reaper panicked"))?
}

/// `nobody`, the user and group the reaper runs as.
const NOBODY: nix::libc::uid_t = 65_534;

/// `capset(2)`'s header and one of its two data words, as `<linux/capability.h>` lays them out.
#[repr(C)]
struct CapHeader {
    version: u32,
    pid: i32,
}

#[repr(C)]
#[derive(Clone, Copy)]
struct CapData {
    effective: u32,
    permitted: u32,
    inheritable: u32,
}

const LINUX_CAPABILITY_VERSION_3: u32 = 0x2008_0522;

/// The reaper's life, in the forked child.
#[expect(
    unsafe_code,
    reason = "the forked child calls the C library's system call wrappers directly"
)]
fn reap(root: &CString) -> ! {
    use nix::libc;
    // SAFETY: each call is a system call on values of this frame or made before the fork, safe in
    // a forked child.
    unsafe {
        let fail = || -> ! { libc::_exit(1) };
        libc::syscall(libc::SYS_close_range, 0_u32, u32::MAX, 0_u32);
        let mut none: libc::sigset_t = std::mem::zeroed();
        libc::sigemptyset(&raw mut none);
        libc::sigprocmask(libc::SIG_SETMASK, &raw const none, std::ptr::null_mut());
        for signal in 1..libc::SIGRTMAX() {
            libc::signal(signal, libc::SIG_DFL);
        }
        if libc::chroot(root.as_ptr()) != 0 || libc::chdir(c"/".as_ptr()) != 0 {
            fail();
        }
        // A number above the kernel's last capability fails, and drops nothing there is to drop.
        for number in 0..64 {
            libc::prctl(libc::PR_CAPBSET_DROP, number, 0, 0, 0);
        }
        if libc::prctl(
            libc::PR_CAP_AMBIENT,
            libc::PR_CAP_AMBIENT_CLEAR_ALL,
            0,
            0,
            0,
        ) != 0
            || libc::prctl(libc::PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0
            || libc::setgroups(0, std::ptr::null()) != 0
            || libc::setresgid(NOBODY, NOBODY, NOBODY) != 0
            || libc::setresuid(NOBODY, NOBODY, NOBODY) != 0
        {
            fail();
        }
        let mut header = CapHeader {
            version: LINUX_CAPABILITY_VERSION_3,
            pid: 0,
        };
        let empty = [CapData {
            effective: 0,
            permitted: 0,
            inheritable: 0,
        }; 2];
        if libc::syscall(libc::SYS_capset, &raw mut header, empty.as_ptr()) != 0
            || libc::prctl(libc::PR_SET_DUMPABLE, 0, 0, 0, 0) != 0
        {
            fail();
        }
        let second = libc::timespec {
            tv_sec: 1,
            tv_nsec: 0,
        };
        loop {
            // With no child to wait for, the wait fails at once; the next orphan comes later.
            if libc::waitpid(-1, std::ptr::null_mut(), libc::__WALL) < 0 {
                libc::nanosleep(&raw const second, std::ptr::null_mut());
            }
        }
    }
}

/// Undo what a container's create made, as far as it got: its cgroup, its mounts, its run
/// directory and its writable layer.
fn remove(run: &Path, root: &Path, layer: &Path, group: &Path) -> io::Result<()> {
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
                // SAFETY: the descriptor is open, as above.
                let namespace = BorrowedFd::borrow_raw(mount_ns);
                setns(namespace, CloneFlags::CLONE_NEWNS)?;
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
                chdir(dir.as_c_str())?;
                // SAFETY: the descriptor is open, as above.
                nix::unistd::write(BorrowedFd::borrow_raw(procs), b"0")?;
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
                Ok(())
            });
        }
    }

    fn spawn(
        &self,
        command: &mut tokio::process::Command,
        process: bool,
    ) -> io::Result<tokio::process::Child> {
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
                    let child = command.spawn()?;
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
        remove(&self.run, &self.root, &self.layer, &self.group)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::description::Addressing;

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

    #[test]
    fn hosts_names_the_hostname_at_each_address() {
        let network = NetworkConfig {
            ipv4: Some(Addressing {
                address: "10.0.0.2".parse().unwrap(),
                prefix_len: 24,
                gateway: "10.0.0.1".parse().unwrap(),
            }),
            ipv6: None,
            resolvers: Vec::new(),
        };
        assert_eq!(
            hosts(&network, "pod"),
            "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n10.0.0.2\tpod\n"
        );
    }

    /// Tests that need root, as the agent is in the guest. A caller that is not root runs the
    /// test again under passwordless sudo, which the GitHub-hosted runner provides, and where that
    /// is not there the test fails: it does not skip.
    mod real_kernel {
        use super::*;
        use crate::system::Medium;
        use crate::v1alpha1 as proto;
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
            for place in ["", "dev", "data", "usr"] {
                let node = root.join(place).join("made-null");
                nix::sys::stat::mknod(
                    &node,
                    nix::sys::stat::SFlag::S_IFCHR,
                    Mode::from_bits_truncate(0o666),
                    nix::sys::stat::makedev(1, 3),
                )?;
                let opened = File::open(&node);
                assert_eq!(
                    opened.err().and_then(|error| error.raw_os_error()),
                    Some(nix::libc::EACCES),
                    "{} opened",
                    node.display()
                );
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
            let (reaper, namespace) = start_reaper(empty.path())?;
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

        /// The reaper keeps no privilege: it runs as `nobody` with no capability, `no_new_privs`
        /// and not dumpable, in an empty root. A container process without `CAP_SYS_PTRACE`, root
        /// as a container's is by default, reaches neither its root nor its memory; with
        /// `CAP_SYS_PTRACE`, which the kernel lets through every such check, its root is empty.
        #[test]
        #[expect(
            unsafe_code,
            reason = "dropping a capability runs in the forked child before it execs"
        )]
        fn the_reaper_keeps_no_privilege_a_container_can_reach() -> io::Result<()> {
            if !root_or_rerun("the_reaper_keeps_no_privilege_a_container_can_reach")? {
                return Ok(());
            }
            let empty = tempfile::tempdir()?;
            fs::set_permissions(empty.path(), fs::Permissions::from_mode(0o555))?;
            let (reaper, _namespace) = start_reaper(empty.path())?;
            let _reaper = Reaper(reaper);
            // The reaper's changes are done once it waits; it waits a second at a time.
            let status_of = || fs::read_to_string(format!("/proc/{reaper}/status"));
            let deadline = Instant::now() + Duration::from_secs(5);
            while !status_of()?.contains("NoNewPrivs:\t1") {
                assert!(Instant::now() < deadline, "{}", status_of()?);
                std::thread::sleep(Duration::from_millis(20));
            }
            std::thread::sleep(Duration::from_millis(100));
            let status = status_of()?;
            for line in [
                "Uid:\t65534\t65534\t65534\t65534",
                "Gid:\t65534\t65534\t65534\t65534",
                "CapInh:\t0000000000000000",
                "CapPrm:\t0000000000000000",
                "CapEff:\t0000000000000000",
                "CapBnd:\t0000000000000000",
                "CapAmb:\t0000000000000000",
                "NoNewPrivs:\t1",
            ] {
                assert!(status.contains(line), "{line} not in {status}");
            }
            // The kernel gives the /proc files of a process that is not dumpable to root.
            assert_eq!(
                fs::metadata(format!("/proc/{reaper}/status"))?.uid(),
                0,
                "the reaper is dumpable"
            );
            assert_eq!(
                fs::read_dir(format!("/proc/{reaper}/root"))?.count(),
                0,
                "the reaper's root is not empty"
            );

            let mut command = Command::new("sh");
            command.args([
                "-c",
                &format!(
                    "ls /proc/{reaper}/root/ >/dev/null 2>&1 && echo root; \
                     (exec 3< /proc/{reaper}/mem) 2>/dev/null && echo mem; echo done"
                ),
            ]);
            // SAFETY: the closure makes one system call and allocates nothing.
            unsafe {
                command.pre_exec(|| {
                    // `CAP_SYS_PTRACE`, by its number.
                    nix::libc::prctl(nix::libc::PR_CAPBSET_DROP, 19, 0, 0, 0);
                    Ok(())
                });
            }
            let out = command.output()?;
            assert_eq!(String::from_utf8_lossy(&out.stdout), "done\n");
            Ok(())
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
            let parent = Path::new(CGROUP).join(format!("mvmd-test-oom-{}", std::process::id()));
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
                command.args(["-c", "x=aaaaaaaa; while :; do x=$x$x; done"]);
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
