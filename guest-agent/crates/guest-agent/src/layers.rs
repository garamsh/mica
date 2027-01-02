//! The plugin layers of a Linux guest and the overlays of `/usr`, `/opt` and `/etc` they are merged
//! in (ADR 0122 item 4). Each tree is an overlay from the boot on: its lowers are the plugins'
//! directories over the image's own tree, and its upper is the root disk's directory for the tree,
//! the one the root's overlay writes it to, so what a user wrote there before stays and what they
//! write now survives every change. A change mounts the new overlay beneath the one there and
//! detaches the old one lazily, so the tree is never empty and a process keeps its open files.
//! What is mounted under the tree is bound again on the new overlay.

use std::ffi::{CString, OsString};
use std::fs;
use std::io;
use std::os::fd::{AsRawFd, OwnedFd};
use std::os::unix::ffi::{OsStrExt, OsStringExt};
use std::os::unix::fs::{DirBuilderExt, MetadataExt};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};

use nix::errno::Errno;
use nix::fcntl::{OFlag, OpenHow, ResolveFlag, open, openat2};
use nix::mount::{MntFlags, MsFlags, mount, umount2};
use nix::sys::stat::Mode;

use crate::mounts::{create_parents, find_block_device};
use crate::system::{Layers, MERGED_TREES};
use crate::uuid::{Filesystem, Uuid};

/// Where the image's EROFS and the root disk are, seen from the booted root: the switch root moves
/// them here, into the directory only the agent uses.
pub(crate) const IMAGE_IN_ROOT: &str = "/run/mica/image";
pub(crate) const DISK_IN_ROOT: &str = "/run/mica/disk";
/// Where a plugin's layer is mounted, by its filesystem UUID.
const LAYERS: &str = "/run/mica/plugins";
/// The root disk's directory for what the merging needs beside the uppers: the work directories,
/// the mount point a new overlay is staged at, and the empty lower of a tree the image lacks.
const ON_DISK: &str = "plugins";
/// `move_mount(2)`'s flag that mounts the source beneath the mount on top of the target.
const MOVE_MOUNT_BENEATH: nix::libc::c_uint = 0x200;
/// `move_mount(2)`'s flag that takes the target from its descriptor alone.
const MOVE_MOUNT_T_EMPTY_PATH: nix::libc::c_uint = 0x40;

/// Where the image, the root disk and the root are at a moment of the guest's life.
#[derive(Debug, Clone)]
pub(crate) struct Paths {
    /// The image's EROFS.
    pub(crate) image: PathBuf,
    /// The root disk, which holds the uppers under `upper`.
    pub(crate) disk: PathBuf,
    /// The root the trees are merged in.
    pub(crate) root: PathBuf,
}

impl Paths {
    /// The paths once the root is switched.
    fn running() -> Self {
        Self {
            image: IMAGE_IN_ROOT.into(),
            disk: DISK_IN_ROOT.into(),
            root: "/".into(),
        }
    }
}

fn is_dir(path: &Path) -> bool {
    fs::symlink_metadata(path).is_ok_and(|meta| meta.is_dir())
}

/// Mount each tree's overlay with the image's own tree alone, at the boot, before the switch root,
/// with the mount `flags`. Work directories an earlier boot of the root disk left are removed
/// first: no overlay uses them.
pub(crate) fn merge_at_boot(paths: &Paths, flags: MsFlags) -> io::Result<()> {
    match fs::remove_dir_all(paths.disk.join(ON_DISK).join("work")) {
        Err(error) if error.kind() != io::ErrorKind::NotFound => return Err(error),
        _ => {}
    }
    for tree in MERGED_TREES {
        merge_tree(paths, tree, &[], 0, false, flags)?;
    }
    Ok(())
}

/// Make `tree` under `paths.root` the overlay of `lowers` (the highest first; one that is no
/// directory is left out) over the image's own tree, with the root disk's `upper/<tree>` as its
/// upper and a work directory of its own for `generation`. With `replace` the new overlay is
/// mounted beneath the one on the tree and the old one detached lazily; without, it is mounted on
/// the tree. The overlay is mounted with `flags`. A tree the root has as a link or a file is not
/// merged.
pub(crate) fn merge_tree(
    paths: &Paths,
    tree: &str,
    lowers: &[PathBuf],
    generation: u64,
    replace: bool,
    flags: MsFlags,
) -> io::Result<()> {
    let target = paths.root.join(tree);
    match fs::symlink_metadata(&target) {
        Ok(meta) if meta.is_dir() => {}
        Ok(_) => return Ok(()),
        Err(error) if error.kind() == io::ErrorKind::NotFound => create_parents(&target)?,
        Err(error) => return Err(error),
    }
    let on_disk = paths.disk.join(ON_DISK);
    let own = paths.image.join(tree);
    let upper = paths.disk.join("upper").join(tree);
    let mut layers: Vec<&Path> = lowers
        .iter()
        .map(PathBuf::as_path)
        .filter(|dir| is_dir(dir))
        .collect();
    let empty = on_disk.join("empty");
    if is_dir(&own) {
        create_upper(&upper, Some(&fs::metadata(&own)?))?;
        layers.push(&own);
    } else {
        create_upper(&upper, None)?;
        create_parents(&empty)?;
        layers.push(&empty);
    }
    // The tree and what is under it are held open, and mounted on as what was opened.
    let root = open(
        &paths.root,
        OFlag::O_PATH | OFlag::O_DIRECTORY | OFlag::O_CLOEXEC,
        Mode::empty(),
    )?;
    let Some(old) = open_beneath(&root, Path::new(tree))? else {
        return Ok(());
    };
    // Opened before the new overlay covers them.
    let below = mounts_under(&target, &old)?;
    let work = on_disk.join("work").join(tree).join(generation.to_string());
    create_parents(&work)?;
    let options = tree_options(&layers, &upper, &work);
    let overlay = |at: &Path| {
        mount(
            Some("overlay"),
            at,
            Some("overlay"),
            flags,
            Some(options.as_str()),
        )
        .map_err(io::Error::from)
    };
    if !replace {
        overlay(&fd_path(&old))?;
        let new = open_beneath(&root, Path::new(tree))?.ok_or(Errno::ENOENT)?;
        return bind_again(&below, &new);
    }
    let stage = on_disk.join("stage").join(tree);
    create_parents(&stage)?;
    overlay(&stage)?;
    let moved = open(&stage, OFlag::O_PATH | OFlag::O_CLOEXEC, Mode::empty())
        .map_err(io::Error::from)
        .and_then(|new| bind_again(&below, &new))
        .and_then(|()| move_beneath(&stage, &old));
    if let Err(error) = moved {
        let _ = umount2(&stage, MntFlags::MNT_DETACH);
        return Err(error);
    }
    umount2(&fd_path(&old), MntFlags::MNT_DETACH).map_err(io::Error::from)
}

/// What `path` names beneath `dir`, held open, reached through no link; none where it names nothing
/// that way.
fn open_beneath(dir: &OwnedFd, path: &Path) -> io::Result<Option<OwnedFd>> {
    let how = OpenHow::new()
        .flags(OFlag::O_PATH | OFlag::O_CLOEXEC)
        .resolve(
            ResolveFlag::RESOLVE_BENEATH
                | ResolveFlag::RESOLVE_NO_SYMLINKS
                | ResolveFlag::RESOLVE_NO_MAGICLINKS,
        );
    match openat2(dir, path, how) {
        Ok(held) => Ok(Some(held)),
        Err(Errno::ENOENT | Errno::ENOTDIR | Errno::ELOOP) => Ok(None),
        Err(error) => Err(error.into()),
    }
}

/// The path that names what `held` has open, whatever its own path has become.
fn fd_path(held: &OwnedFd) -> PathBuf {
    format!("/proc/thread-self/fd/{}", held.as_raw_fd()).into()
}

/// The ID, as `mountinfo` has it, of the mount that `held` was opened in.
fn mount_of(held: &OwnedFd) -> io::Result<u64> {
    let info = fs::read_to_string(format!("/proc/thread-self/fdinfo/{}", held.as_raw_fd()))?;
    info.lines()
        .find_map(|line| line.strip_prefix("mnt_id:")?.trim().parse().ok())
        .ok_or_else(|| io::Error::other("fdinfo names no mount"))
}

/// The mounts under the tree at `at`, held open as `tree`, such as a volume or a file a container
/// has bound over its `/etc`, each by its path in the tree and held open. A new overlay on the tree
/// or beneath it shows none of them. One that its path does not lead to any more, as where a folder
/// above it was moved, is left out.
fn mounts_under(at: &Path, tree: &OwnedFd) -> io::Result<Vec<(PathBuf, OwnedFd)>> {
    let mounts = fs::read_to_string("/proc/thread-self/mountinfo")?;
    let mut points: Vec<(PathBuf, u64)> = mounts
        .lines()
        .filter_map(|line| {
            let mut fields = line.split(' ');
            let id = fields.next()?.parse().ok()?;
            let point = unescaped(fields.nth(3)?);
            let path = Path::new(&point).strip_prefix(at).ok()?.to_owned();
            (!path.as_os_str().is_empty()).then_some((path, id))
        })
        .collect();
    // A mount comes before those under it, which go with it.
    points.sort();
    let mut below: Vec<(PathBuf, OwnedFd)> = Vec::new();
    for (path, id) in points {
        if below
            .last()
            .is_some_and(|(above, _)| path.starts_with(above))
        {
            continue;
        }
        if let Some(held) = open_beneath(tree, &path)?
            && mount_of(&held)? == id
        {
            below.push((path, held));
        }
    }
    Ok(below)
}

/// A path as `mountinfo` writes it, its spaces, tabs, line ends and backslashes as octal escapes.
fn unescaped(point: &str) -> OsString {
    let mut bytes = point.bytes();
    let mut path = Vec::with_capacity(point.len());
    while let Some(byte) = bytes.next() {
        if byte != b'\\' {
            path.push(byte);
            continue;
        }
        let code = bytes
            .by_ref()
            .take(3)
            .fold(0, |code, digit| code * 8 + u32::from(digit - b'0'));
        path.extend(u8::try_from(code));
    }
    OsString::from_vec(path)
}

/// Bind each of the mounts `below` at its path in `tree`, with its own flags and what is mounted
/// under it. One whose path `tree` does not have is left out.
fn bind_again(below: &[(PathBuf, OwnedFd)], tree: &OwnedFd) -> io::Result<()> {
    for (path, held) in below {
        let Some(target) = open_beneath(tree, path)? else {
            continue;
        };
        match mount(
            Some(&fd_path(held)),
            &fd_path(&target),
            None::<&str>,
            MsFlags::MS_BIND | MsFlags::MS_REC,
            None::<&str>,
        ) {
            // Removed since it was opened.
            Ok(()) | Err(Errno::ENOENT) => {}
            Err(error) => return Err(error.into()),
        }
    }
    Ok(())
}

/// The options of a tree's overlay over `lowers` (the highest first), with `upper` and `work`.
///
/// `index=off`: the upper is a directory inside the upper of the root's overlay, and while a change
/// is merged the old and the new overlay of the tree share it. A kernel built with
/// `CONFIG_OVERLAY_FS_INDEX`, as the guest's is, refuses such an upper with `EBUSY` unless the mount
/// turns the inodes index off; with it off the kernel only logs the sharing (garamsh/mica#1205).
fn tree_options(lowers: &[&Path], upper: &Path, work: &Path) -> String {
    let lowerdir: Vec<String> = lowers.iter().map(|dir| dir.display().to_string()).collect();
    format!(
        "lowerdir={},upperdir={},workdir={},index=off",
        lowerdir.join(":"),
        upper.display(),
        work.display()
    )
}

/// Create the upper directory of a tree with the mode and owner of the image's, so the tree looks
/// the same once it is an overlay, or root's 0755 for a tree the image lacks. One that exists, as
/// the root's overlay or an earlier boot left it, is kept.
fn create_upper(upper: &Path, own: Option<&fs::Metadata>) -> io::Result<()> {
    if is_dir(upper) {
        return Ok(());
    }
    if let Some(parent) = upper.parent() {
        create_parents(parent)?;
    }
    let mode = own.map_or(0o755, |meta| meta.mode() & 0o7777);
    fs::DirBuilder::new().mode(mode).create(upper)?;
    if let Some(meta) = own {
        std::os::unix::fs::chown(upper, Some(meta.uid()), Some(meta.gid()))?;
        // The mode again: the umask may have taken bits from it.
        fs::set_permissions(upper, std::os::unix::fs::PermissionsExt::from_mode(mode))?;
    }
    Ok(())
}

/// Move the mount at `source` beneath the mount that `target` was opened on, which stays on top.
#[expect(unsafe_code, reason = "move_mount has no safe wrapper in a dependency")]
fn move_beneath(source: &Path, target: &OwnedFd) -> io::Result<()> {
    let source = CString::new(source.as_os_str().as_bytes())?;
    // SAFETY: both pointers are to NUL-terminated strings that live through the call, which only
    // reads them.
    let moved = unsafe {
        nix::libc::syscall(
            nix::libc::SYS_move_mount,
            nix::libc::AT_FDCWD,
            source.as_ptr(),
            target.as_raw_fd(),
            c"".as_ptr(),
            MOVE_MOUNT_BENEATH | MOVE_MOUNT_T_EMPTY_PATH,
        )
    };
    if moved == 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    }
}

/// The plugin layers of the booted guest, through the `mount` and `move_mount` system calls.
#[derive(Debug, Default)]
pub struct LinuxLayers {
    /// The last generation a merge used, which names its work directory.
    generation: AtomicU64,
}

impl Layers for LinuxLayers {
    fn mount(&self, uuid: &Uuid) -> io::Result<PathBuf> {
        let dir = Path::new(LAYERS).join(uuid.to_string());
        // A directory on another device than its parent's is the layer mounted by an earlier call.
        if let (Ok(at), Ok(parent)) = (fs::metadata(&dir), fs::metadata(LAYERS))
            && at.dev() != parent.dev()
        {
            return Ok(dir);
        }
        let device = find_block_device(Filesystem::Erofs, uuid)?;
        create_parents(&dir)?;
        mount(
            Some(device.as_path()),
            &dir,
            Some("erofs"),
            MsFlags::MS_RDONLY | MsFlags::MS_NODEV,
            None::<&str>,
        )
        .map_err(io::Error::from)?;
        Ok(dir)
    }

    fn unmount(&self, uuid: &Uuid) -> io::Result<()> {
        let dir = Path::new(LAYERS).join(uuid.to_string());
        match umount2(&dir, MntFlags::MNT_DETACH) {
            // Not a mount point: the layer is not mounted.
            Ok(()) | Err(nix::errno::Errno::EINVAL | nix::errno::Errno::ENOENT) => {}
            Err(errno) => return Err(errno.into()),
        }
        let _ = fs::remove_dir(&dir);
        Ok(())
    }

    fn image_os_release(&self) -> io::Result<String> {
        let image = Path::new(IMAGE_IN_ROOT);
        fs::read_to_string(image.join("etc/os-release"))
            .or_else(|_| fs::read_to_string(image.join("usr/lib/os-release")))
    }

    fn read(&self, layer: &Path, relative: &str) -> io::Result<Option<String>> {
        match fs::read_to_string(layer.join(relative)) {
            Ok(text) => Ok(Some(text)),
            Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(None),
            Err(error) => Err(error),
        }
    }

    fn merge(&self, tree: &str, lowers: &[PathBuf]) -> io::Result<()> {
        let generation = self.generation.fetch_add(1, Ordering::SeqCst) + 1;
        merge_tree(
            &Paths::running(),
            tree,
            lowers,
            generation,
            true,
            MsFlags::empty(),
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Read;
    use std::process::Command;

    /// Whether the caller is root and so goes on. Otherwise it runs the test `name` of this module
    /// alone under passwordless sudo, requires that to have passed, and reports that the caller is
    /// done. Where sudo is not there the test fails: it does not skip.
    fn root_or_rerun(name: &str) -> io::Result<bool> {
        if fs::metadata("/proc/self")?.uid() == 0 {
            return Ok(true);
        }
        let full = format!("layers::tests::{name}");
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

    /// An image, a root disk, two plugin layers and the root's overlay over the first two, in a
    /// directory. Dropping it unmounts everything mounted under it.
    struct Guest {
        dir: tempfile::TempDir,
    }

    impl Guest {
        /// Make the guest in a mount namespace of the calling thread's own, every mount in it
        /// private, as a guest's are under its agent. A host's mounts are commonly shared, as
        /// systemd makes `/`, and `move_mount` with `MOVE_MOUNT_BENEATH` refuses a shared one
        /// with `EINVAL`.
        fn new() -> io::Result<Self> {
            nix::sched::unshare(nix::sched::CloneFlags::CLONE_NEWNS)?;
            mount(
                None::<&str>,
                "/",
                None::<&str>,
                MsFlags::MS_REC | MsFlags::MS_PRIVATE,
                None::<&str>,
            )?;
            let dir = tempfile::tempdir()?;
            let at = |path: &str| dir.path().join(path);
            for (path, content) in [
                ("image/usr/bin/tool", "image"),
                ("image/usr/bin/only-image", "image"),
                ("image/etc/hostname", "image"),
                ("layer-a/usr/bin/tool", "a"),
                ("layer-a/opt/a/thing", "a"),
                ("layer-b/usr/bin/tool", "b"),
            ] {
                create_parents(at(path).parent().unwrap_or(dir.path()))?;
                fs::write(at(path), content)?;
            }
            for path in ["disk/upper", "disk/work", "root"] {
                create_parents(&at(path))?;
            }
            let guest = Self { dir };
            guest.mount_root()?;
            Ok(guest)
        }

        fn path(&self, path: &str) -> PathBuf {
            self.dir.path().join(path)
        }

        fn paths(&self) -> Paths {
            Paths {
                image: self.path("image"),
                disk: self.path("disk"),
                root: self.path("root"),
            }
        }

        /// The root's overlay, as the boot mounts it before the trees'.
        fn mount_root(&self) -> io::Result<()> {
            let options = format!(
                "lowerdir={},upperdir={},workdir={}",
                self.path("image").display(),
                self.path("disk/upper").display(),
                self.path("disk/work").display()
            );
            mount(
                Some("overlay"),
                &self.path("root"),
                Some("overlay"),
                MsFlags::empty(),
                Some(options.as_str()),
            )
            .map_err(io::Error::from)
        }

        fn merge(&self, tree: &str, layers: &[&str], generation: u64) -> io::Result<()> {
            let lowers: Vec<PathBuf> = layers
                .iter()
                .map(|layer| self.path(layer).join(tree))
                .collect();
            merge_tree(
                &self.paths(),
                tree,
                &lowers,
                generation,
                true,
                MsFlags::empty(),
            )
        }

        fn read(&self, path: &str) -> io::Result<String> {
            fs::read_to_string(self.path("root").join(path))
        }

        /// Every mount under the directory, the deepest first, as a Machine's stop leaves none.
        fn unmount_all(&self) {
            for _ in 0..8 {
                let mounts = fs::read_to_string("/proc/thread-self/mountinfo").unwrap_or_default();
                let mut points: Vec<&str> = mounts
                    .lines()
                    .filter_map(|line| line.split(' ').nth(4))
                    .filter(|point| Path::new(point).starts_with(self.dir.path()))
                    .collect();
                if points.is_empty() {
                    return;
                }
                points.sort_by_key(|point| std::cmp::Reverse(point.len()));
                for point in points {
                    let _ = umount2(point, MntFlags::MNT_DETACH);
                }
            }
        }
    }

    impl Drop for Guest {
        fn drop(&mut self) {
            self.unmount_all();
        }
    }

    #[test]
    fn a_trees_overlay_turns_the_index_off_since_its_upper_is_shared() {
        let options = tree_options(
            &[
                Path::new("/run/mica/plugins/a/usr"),
                Path::new("/mnt/image/usr"),
            ],
            Path::new("/mnt/disk/upper/usr"),
            Path::new("/mnt/disk/plugins/work/usr/0"),
        );
        assert_eq!(
            options,
            "lowerdir=/run/mica/plugins/a/usr:/mnt/image/usr,upperdir=/mnt/disk/upper/usr,\
             workdir=/mnt/disk/plugins/work/usr/0,index=off"
        );
    }

    #[test]
    fn a_change_keeps_an_open_file_readable_and_shows_the_new_layers() -> io::Result<()> {
        if !root_or_rerun("a_change_keeps_an_open_file_readable_and_shows_the_new_layers")? {
            return Ok(());
        }
        let guest = Guest::new()?;
        merge_at_boot(&guest.paths(), MsFlags::empty())?;
        assert_eq!(guest.read("usr/bin/tool")?, "image");
        guest.merge("usr", &["layer-a"], 1)?;
        assert_eq!(guest.read("usr/bin/tool")?, "a");
        let mut held = fs::File::open(guest.path("root/usr/bin/tool"))?;

        guest.merge("usr", &["layer-b"], 2)?;

        // The process that had the file open reads the layer it opened, which the change left.
        let mut content = String::new();
        held.read_to_string(&mut content)?;
        assert_eq!(content, "a");
        // A new open sees the new layer, over the image's own tree, which is still merged.
        assert_eq!(guest.read("usr/bin/tool")?, "b");
        assert_eq!(guest.read("usr/bin/only-image")?, "image");
        // Two layers merge with the later one on top; none leaves the image's tree alone.
        guest.merge("usr", &["layer-b", "layer-a"], 3)?;
        assert_eq!(guest.read("usr/bin/tool")?, "b");
        guest.merge("usr", &[], 4)?;
        assert_eq!(guest.read("usr/bin/tool")?, "image");
        // The tree stays one mount on the root's overlay: each old overlay is detached.
        let mounts = fs::read_to_string("/proc/thread-self/mountinfo")?;
        let target = guest.path("root/usr").display().to_string();
        let on_tree = mounts
            .lines()
            .filter(|line| line.split(' ').nth(4) == Some(target.as_str()))
            .count();
        assert_eq!(on_tree, 1);
        Ok(())
    }

    #[test]
    fn a_change_keeps_what_is_mounted_under_its_tree() -> io::Result<()> {
        if !root_or_rerun("a_change_keeps_what_is_mounted_under_its_tree")? {
            return Ok(());
        }
        let guest = Guest::new()?;
        merge_at_boot(&guest.paths(), MsFlags::empty())?;
        // A file bound over one of the tree's, as a container's /etc/resolv.conf is, and a volume
        // with a file of its own mounted in the tree.
        fs::write(guest.path("given"), "given")?;
        mount(
            Some(&guest.path("given")),
            &guest.path("root/etc/hostname"),
            None::<&str>,
            MsFlags::MS_BIND,
            None::<&str>,
        )?;
        create_parents(&guest.path("root/etc/volume"))?;
        mount(
            Some("tmpfs"),
            &guest.path("root/etc/volume"),
            Some("tmpfs"),
            MsFlags::empty(),
            None::<&str>,
        )?;
        fs::write(guest.path("root/etc/volume/file"), "kept")?;

        // As a container's tree changes, over the one there, and as the guest's does, beneath it.
        for (generation, replace) in [(1, false), (2, false), (3, true), (4, true)] {
            merge_tree(
                &guest.paths(),
                "etc",
                &[],
                generation,
                replace,
                MsFlags::empty(),
            )?;
            assert_eq!(guest.read("etc/hostname")?, "given", "change {generation}");
            assert_eq!(
                guest.read("etc/volume/file")?,
                "kept",
                "change {generation}"
            );
        }
        // The file is the bound one still, so a write in place reaches the tree.
        fs::write(guest.path("given"), "rewritten")?;
        assert_eq!(guest.read("etc/hostname")?, "rewritten");
        Ok(())
    }

    /// A guest whose `/etc` has a volume at `app/data` and one at `other`, changed once, and whose
    /// `app` was then removed. The overlay the change hid keeps a volume at `app/data`, which the
    /// kernel still lists by that path.
    fn removed_above_a_volume() -> io::Result<Guest> {
        let guest = Guest::new()?;
        merge_at_boot(&guest.paths(), MsFlags::empty())?;
        for volume in ["app/data", "other"] {
            let at = guest.path("root/etc").join(volume);
            create_parents(&at)?;
            mount(
                Some("tmpfs"),
                &at,
                Some("tmpfs"),
                MsFlags::empty(),
                None::<&str>,
            )?;
            fs::write(at.join("file"), "kept")?;
        }
        merge_tree(&guest.paths(), "etc", &[], 1, false, MsFlags::empty())?;
        umount2(&guest.path("root/etc/app/data"), MntFlags::empty())?;
        fs::remove_dir(guest.path("root/etc/app/data"))?;
        fs::remove_dir(guest.path("root/etc/app"))?;
        Ok(guest)
    }

    fn mounted_under(dir: &Path) -> io::Result<bool> {
        Ok(fs::read_to_string("/proc/thread-self/mountinfo")?
            .lines()
            .filter_map(|line| line.split(' ').nth(4))
            .any(|point| Path::new(point).starts_with(dir)))
    }

    #[test]
    fn a_change_leaves_out_a_mount_that_its_path_does_not_lead_to() -> io::Result<()> {
        if !root_or_rerun("a_change_leaves_out_a_mount_that_its_path_does_not_lead_to")? {
            return Ok(());
        }
        let guest = removed_above_a_volume()?;

        merge_tree(&guest.paths(), "etc", &[], 2, false, MsFlags::empty())?;
        assert_eq!(guest.read("etc/other/file")?, "kept");

        // A folder made at the old path is not the volume, and stays an ordinary folder.
        create_parents(&guest.path("root/etc/app/data"))?;
        merge_tree(&guest.paths(), "etc", &[], 3, true, MsFlags::empty())?;
        assert_eq!(guest.read("etc/other/file")?, "kept");
        fs::remove_dir(guest.path("root/etc/app/data"))?;
        Ok(())
    }

    #[test]
    fn a_change_leaves_out_a_mount_on_a_folder_that_left_with_its_layer() -> io::Result<()> {
        if !root_or_rerun("a_change_leaves_out_a_mount_on_a_folder_that_left_with_its_layer")? {
            return Ok(());
        }
        let guest = Guest::new()?;
        merge_at_boot(&guest.paths(), MsFlags::empty())?;
        guest.merge("opt", &["layer-a"], 1)?;
        mount(
            Some("tmpfs"),
            &guest.path("root/opt/a"),
            Some("tmpfs"),
            MsFlags::empty(),
            None::<&str>,
        )?;

        guest.merge("opt", &[], 2)?;

        assert!(!guest.path("root/opt/a").exists());
        Ok(())
    }

    #[test]
    fn a_change_resolves_each_mount_beneath_its_tree() -> io::Result<()> {
        if !root_or_rerun("a_change_resolves_each_mount_beneath_its_tree")? {
            return Ok(());
        }
        let guest = removed_above_a_volume()?;
        create_parents(&guest.path("outside/data"))?;
        std::os::unix::fs::symlink(guest.path("outside"), guest.path("root/etc/app"))?;

        merge_tree(&guest.paths(), "etc", &[], 2, false, MsFlags::empty())?;

        assert_eq!(guest.read("etc/other/file")?, "kept");
        assert!(!mounted_under(&guest.path("outside"))?);
        Ok(())
    }

    #[test]
    fn a_write_under_a_tree_survives_every_change_and_the_next_boot() -> io::Result<()> {
        if !root_or_rerun("a_write_under_a_tree_survives_every_change_and_the_next_boot")? {
            return Ok(());
        }
        let guest = Guest::new()?;
        merge_at_boot(&guest.paths(), MsFlags::empty())?;
        guest.merge("usr", &["layer-a"], 1)?;
        guest.merge("opt", &["layer-a"], 1)?;
        guest.merge("etc", &[], 1)?;
        // A tree the image lacks is made, and merges what a layer has of it.
        assert_eq!(guest.read("opt/a/thing")?, "a");
        fs::write(guest.path("root/usr/bin/mine"), "mine")?;
        fs::write(guest.path("root/usr/bin/tool"), "edited")?;
        fs::write(guest.path("root/etc/hostname"), "edited")?;

        guest.merge("usr", &["layer-b"], 2)?;
        assert_eq!(guest.read("usr/bin/mine")?, "mine");
        // The upper's copy is on top of every layer.
        assert_eq!(guest.read("usr/bin/tool")?, "edited");
        guest.merge("usr", &[], 3)?;
        assert_eq!(guest.read("usr/bin/mine")?, "mine");

        // The writes are in the root disk's upper, where the root's overlay has always put them.
        guest.unmount_all();
        assert_eq!(
            fs::read_to_string(guest.path("disk/upper/usr/bin/mine"))?,
            "mine"
        );
        assert_eq!(
            fs::read_to_string(guest.path("disk/upper/etc/hostname"))?,
            "edited"
        );
        // The next boot finds them, and removes the work directories the last one left.
        guest.mount_root()?;
        merge_at_boot(&guest.paths(), MsFlags::empty())?;
        assert_eq!(guest.read("usr/bin/mine")?, "mine");
        assert_eq!(guest.read("etc/hostname")?, "edited");
        assert!(!guest.path("disk/plugins/work/usr/3").exists());
        // The control: the layer is gone after that boot, so what was read came from the disk.
        assert!(guest.read("opt/a/thing").is_err());
        Ok(())
    }
}
