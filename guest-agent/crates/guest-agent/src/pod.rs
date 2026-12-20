//! The kernel side of a Pod-form guest on Linux (ADR 0193 items 2, 3 and 7.1): a tmpfs of the
//! agent's own as the root, cgroup v2 with a group per container, ext4 project quotas, the Pod's
//! volumes, and each container's root, mount namespace and PID namespace.
//!
//! A container's root is assembled in the agent's mount namespace under
//! `/run/mvmd/containers/<name>/root`, a shared mount, so what the agent mounts there later (a
//! plugin's trees) reaches the container's namespace, a slave copy that has pivoted into it.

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
use nix::unistd::{chdir, chroot, pivot_root};

use crate::containers::ContainerSpec;
use crate::description::NetworkConfig;
use crate::exec::lock;
use crate::layers::{DISK_IN_ROOT, Paths, merge_at_boot, merge_tree};
use crate::mounts::{
    create_dir_if_absent, create_parents, find_block_device, free_initramfs, mount_at,
    place_files_in, resolve_target, resolve_within,
};
use crate::system::{Medium, Pod, Sandbox, VolumeSpec};
use crate::uuid::Filesystem;

/// Where the root disk is mounted before the switch, and the tmpfs that becomes the root.
const DISK: &str = "/mnt/disk";
const NEW_ROOT: &str = "/mnt/root";
/// Where each container's root, files and run state are, by its name.
const CONTAINERS: &str = "/run/mvmd/containers";
/// Where a memory or an image volume is mounted, by its name.
const MEMORY_VOLUMES: &str = "/run/mvmd/volumes";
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
    mount(
        None::<&str>,
        target,
        None::<&str>,
        MsFlags::MS_BIND | MsFlags::MS_REMOUNT | MsFlags::MS_RDONLY | flags,
        None::<&str>,
    )
    .map_err(io::Error::from)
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
                MsFlags::empty(),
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
            merge_at_boot(&Paths {
                image: image.to_owned(),
                disk: layer.to_owned(),
                root: root.to_owned(),
            }),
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
            at("make the root read-only", read_only(root, MsFlags::empty()))?;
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
            let target = resolve_target(root, &mount.path)?;
            create_parents(&target)?;
            bind(&source, &target)?;
            if mount.read_only || *image {
                read_only(&target, MsFlags::empty())?;
            }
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
        MsFlags::MS_NOSUID | MsFlags::MS_NOEXEC,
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
            MsFlags::empty(),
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

    fn prepare(&self, volumes: &[VolumeSpec], network: &NetworkConfig) -> io::Result<()> {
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
        Ok(())
    }

    fn create(&self, spec: &ContainerSpec, image: &Path) -> io::Result<Arc<dyn Sandbox>> {
        let run = Path::new(CONTAINERS).join(&spec.name);
        let root = run.join("root");
        let layer = Path::new(DISK_IN_ROOT).join("containers").join(&spec.name);
        let group = Path::new(POD_GROUP).join(&spec.name);
        let made = (|| {
            self.assemble(spec, image, &root, &layer, &run)?;
            create_dir_if_absent(&group)?;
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
            let procs = fs::OpenOptions::new()
                .write(true)
                .custom_flags(nix::libc::O_CLOEXEC)
                .open(group.join("cgroup.procs"))?;
            let mount_ns = at("make the mount namespace", mount_namespace(&root))?;
            Ok((procs, mount_ns))
        })();
        let (procs, mount_ns) = match made {
            Ok(made) => made,
            Err(error) => {
                let _ = remove(&run, &root, &layer, &group);
                return Err(error);
            }
        };
        let keep = spec.capabilities.as_ref().map(|kept| {
            kept.iter()
                .fold(0_u64, |mask, number| mask | (1_u64 << number))
        });
        Ok(Arc::new(LinuxSandbox {
            run,
            root,
            layer,
            group,
            image: image.to_owned(),
            procs: OwnedFd::from(procs),
            mount_ns,
            pid_ns: Mutex::new(None),
            keep,
            no_new_privileges: spec.no_new_privileges,
            generation: AtomicU64::new(0),
        }))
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
    /// The PID namespace of the container's process, once it has started.
    pid_ns: Mutex<Option<OwnedFd>>,
    /// The capabilities kept, one bit per number; `None` keeps every one.
    keep: Option<u64>,
    no_new_privileges: bool,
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
                    // PID 1 of the container's namespace mounts the `/proc` that shows it.
                    mount(
                        Some("proc"),
                        "/proc",
                        Some("proc"),
                        MsFlags::MS_NOSUID | MsFlags::MS_NODEV | MsFlags::MS_NOEXEC,
                        None::<&str>,
                    )?;
                }
                chdir(dir.as_c_str())?;
                // SAFETY: the descriptor is open, as above.
                nix::unistd::write(BorrowedFd::borrow_raw(procs), b"0")?;
                if let Some(keep) = keep {
                    for number in 0..64_u64 {
                        if keep & (1 << number) == 0 {
                            // A number above the kernel's last capability fails, and drops
                            // nothing there is to drop.
                            nix::libc::prctl(nix::libc::PR_CAPBSET_DROP, number, 0, 0, 0);
                        }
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
        // The thread's namespace for its children changes, and the thread ends with the spawn.
        std::thread::scope(|scope| {
            scope
                .spawn(|| {
                    let _entered = runtime.enter();
                    match (process, pid_ns.as_ref()) {
                        (true, _) => unshare(CloneFlags::CLONE_NEWPID)?,
                        (false, Some(namespace)) => setns(namespace, CloneFlags::CLONE_NEWPID)?,
                        (false, None) => {
                            return Err(io::Error::other(
                                "the container's process has not started",
                            ));
                        }
                    }
                    let child = command.spawn()?;
                    if process && let Some(pid) = child.id() {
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
}
