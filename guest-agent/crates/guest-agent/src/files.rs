//! The guest's files: read in chunks, replace whole, patch by digest, list and search.
//!
//! A listing and a search act on what their path names after following symbolic links. A read, a
//! write and a patch follow no link at any component of their path, since code in the guest can
//! plant one where a client reads or writes: a link at any component refuses a read or a patch, a
//! link at any component but the last refuses a write before anything is written, and a link at a
//! write's final component is replaced as a rename over it replaces it.

use std::collections::HashMap;
use std::ffi::{OsStr, OsString};
use std::fs;
use std::hash::{DefaultHasher, Hasher as _};
use std::io::{self, Read as _, Seek as _};
use std::os::fd::{AsRawFd, OwnedFd};
use std::os::unix::fs::MetadataExt as _;
use std::path::{Component, Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Weak};

use globset::{GlobBuilder, GlobMatcher};
use nix::errno::Errno;
use nix::fcntl::{AtFlags, OFlag, OpenHow, ResolveFlag};
use nix::sys::stat::{FileStat, Mode, SFlag};
use nix::unistd::UnlinkatFlags;
use tokio::fs::File;
use tokio::io::{AsyncReadExt as _, AsyncWriteExt};
use tokio::sync::{Mutex, OwnedMutexGuard};

use crate::digest::{Digest, Hasher};
use crate::error::{Error, Expected};
use crate::v1alpha1::{EntryKind, FileEntry, Ids, PatchOutcome};

const READ_SIZE: usize = 64 * 1024;

/// A path from a request must be absolute, so the agent's own working directory never decides.
fn absolute(path: &str) -> Result<&Path, Error> {
    let path = Path::new(path);
    if path.is_absolute() {
        Ok(path)
    } else {
        Err(Error::Invalid(format!(
            "path {} is not absolute",
            path.display()
        )))
    }
}

fn not_regular(path: &Path) -> Error {
    Error::WrongKind {
        path: path.display().to_string(),
        expected: Expected::File,
    }
}

fn from_errno(context: &str, path: &Path, errno: Errno) -> Error {
    Error::from_io(context, path, io::Error::from(errno))
}

/// A component that is a link or anything but a directory, where the path needs a directory.
fn not_directory(path: &Path) -> Error {
    Error::WrongKind {
        path: path.display().to_string(),
        expected: Expected::Directory,
    }
}

/// Opens the regular file `place` names, following no link: a link at the name is no regular file.
/// The open does not wait for a writer, so a FIFO is refused where it would otherwise hold a thread
/// for good.
fn open_regular(place: &Place) -> Result<std::fs::File, Error> {
    let fd = nix::fcntl::openat(
        place.dir.as_ref(),
        place.name.as_os_str(),
        OFlag::O_RDONLY | OFlag::O_NOFOLLOW | OFlag::O_NONBLOCK | OFlag::O_CLOEXEC,
        Mode::empty(),
    )
    .map_err(|e| match e {
        Errno::ELOOP => not_regular(&place.path),
        e => from_errno("open", &place.path, e),
    })?;
    let file = std::fs::File::from(fd);
    let metadata = file
        .metadata()
        .map_err(|e| Error::from_io("stat", &place.path, e))?;
    if metadata.is_file() {
        Ok(file)
    } else {
        Err(not_regular(&place.path))
    }
}

/// Opens a directory for the walk. Reading, not `O_PATH`, so the last one can be synced.
const DIRECTORY: OFlag = OFlag::O_RDONLY
    .union(OFlag::O_DIRECTORY)
    .union(OFlag::O_CLOEXEC);

/// The directory a read, a write or a patch finds its file in, opened without following a link,
/// and the file's name in it.
struct Place {
    dir: Arc<OwnedFd>,
    name: OsString,
    /// The path the request named, with no `.` and no repeated `/`: what messages name.
    path: PathBuf,
    /// The path under the root the call resolves beneath, which the lock names.
    key: PathBuf,
}

/// Whether a missing directory of the path is created or refused as not found.
#[derive(Clone, Copy)]
enum Parents {
    /// Created, given to the owner when there is one.
    Create(Option<Owner>),
    Existing,
}

/// Opens the directory `path` names its file in, following no link at any component. A component
/// that is a link or anything but a directory is refused; one that is missing is created with
/// `Parents::Create`, as a directory of mode 0700 owned by the owner it names or else the agent's
/// user, and is not found
/// otherwise. Every refusal comes before the first directory is created: below a missing one,
/// everything is missing too.
fn place(root: &Path, path: &str, parents: Parents) -> Result<Place, Error> {
    let path = absolute(path)?;
    let mut names = Vec::new();
    for component in path.components() {
        match component {
            Component::RootDir | Component::CurDir => {}
            Component::Normal(name) => names.push(name),
            Component::ParentDir | Component::Prefix(_) => {
                return Err(Error::Invalid(format!(
                    "path {} is not clean",
                    path.display()
                )));
            }
        }
    }
    let Some((name, inner)) = names.split_last() else {
        return Err(Error::Invalid(format!("{} names no file", path.display())));
    };
    let relative: PathBuf = names.iter().collect();
    let named: PathBuf = Path::new("/").join(&relative);
    let key = root.join(&relative);
    let root = nix::fcntl::open(root, DIRECTORY, Mode::empty())
        .map_err(|e| from_errno("open", Path::new("/"), e))?;
    let inner: PathBuf = inner.iter().collect();
    let dir = match beneath(&root, &inner) {
        Some(dir) => dir,
        None => walk(root, &inner, parents)?,
    };
    Ok(Place {
        dir: Arc::new(dir),
        name: name.to_os_string(),
        path: named,
        key,
    })
}

/// Opens the directory at the absolute `path`, following no link at any component.
pub(crate) fn open_directory(path: &Path) -> Result<OwnedFd, Error> {
    let root = nix::fcntl::open("/", DIRECTORY, Mode::empty())
        .map_err(|e| from_errno("open", Path::new("/"), e))?;
    let inner = path
        .strip_prefix("/")
        .map_err(|_| Error::Invalid(format!("path {} is not absolute", path.display())))?;
    match beneath(&root, inner) {
        Some(dir) => Ok(dir),
        None => walk(root, inner, Parents::Existing),
    }
}

/// The directory `inner` names under `root` in one `openat2` that follows no link and stays
/// beneath the root, or `None` when that does not open it: a component is missing, a link or not
/// a directory, or the kernel has no `openat2` (before Linux 5.6). The walk then decides.
fn beneath(root: &OwnedFd, inner: &Path) -> Option<OwnedFd> {
    let inner = if inner.as_os_str().is_empty() {
        Path::new(".")
    } else {
        inner
    };
    let how = OpenHow::new().flags(DIRECTORY).resolve(
        ResolveFlag::RESOLVE_NO_SYMLINKS
            | ResolveFlag::RESOLVE_NO_MAGICLINKS
            | ResolveFlag::RESOLVE_BENEATH,
    );
    nix::fcntl::openat2(root, inner, how).ok()
}

/// Opens `inner` under `root` one component at a time, each with `O_NOFOLLOW`.
fn walk(root: OwnedFd, inner: &Path, parents: Parents) -> Result<OwnedFd, Error> {
    let mut dir = root;
    let mut walked = PathBuf::from("/");
    for name in inner.iter() {
        walked.push(name);
        dir = match enter(&dir, name) {
            Ok(next) => next,
            Err(Errno::ENOENT) => match parents {
                Parents::Create(owner) => make(&dir, name, &walked, owner)?,
                Parents::Existing => return Err(Error::NotFound(walked.display().to_string())),
            },
            // A link opened with O_NOFOLLOW and O_DIRECTORY is ENOTDIR or ELOOP.
            Err(Errno::ENOTDIR | Errno::ELOOP) => return Err(not_directory(&walked)),
            Err(e) => return Err(from_errno("open", &walked, e)),
        };
    }
    Ok(dir)
}

fn enter(dir: &OwnedFd, name: &OsStr) -> Result<OwnedFd, Errno> {
    nix::fcntl::openat(dir, name, DIRECTORY | OFlag::O_NOFOLLOW, Mode::empty())
}

/// Creates the directory `name` in `dir`, mode 0700 and owned by `owner` or else the agent's user,
/// and opens it. A directory another process made there first is entered as it is.
fn make(dir: &OwnedFd, name: &OsStr, path: &Path, owner: Option<Owner>) -> Result<OwnedFd, Error> {
    let made = match nix::sys::stat::mkdirat(dir, name, Mode::S_IRWXU) {
        Ok(()) => true,
        Err(Errno::EEXIST) => false,
        Err(e) => return Err(from_errno("create the directory", path, e)),
    };
    let opened = enter(dir, name).map_err(|e| match e {
        Errno::ENOTDIR | Errno::ELOOP => not_directory(path),
        e => from_errno("open", path, e),
    })?;
    if made {
        // A set-group-ID parent gives the directory its group and its set-group-ID bit, so both
        // are set again.
        let (uid, gid) = match owner {
            Some(Owner { uid, gid }) => (
                nix::unistd::Uid::from_raw(uid),
                nix::unistd::Gid::from_raw(gid),
            ),
            None => (nix::unistd::geteuid(), nix::unistd::getegid()),
        };
        nix::unistd::fchown(&opened, Some(uid), Some(gid))
            .map_err(|e| from_errno("set the owner of", path, e))?;
        nix::sys::stat::fchmod(&opened, Mode::S_IRWXU)
            .map_err(|e| from_errno("set the mode of", path, e))?;
    }
    Ok(opened)
}

/// What the place's name holds, without following a link: `None` for nothing or a link, which a
/// write replaces; a regular file's status; and a refusal for anything else.
fn current(place: &Place) -> Result<Option<FileStat>, Error> {
    match nix::sys::stat::fstatat(
        place.dir.as_ref(),
        place.name.as_os_str(),
        AtFlags::AT_SYMLINK_NOFOLLOW,
    ) {
        Ok(stat) => match SFlag::from_bits_truncate(stat.st_mode & SFlag::S_IFMT.bits()) {
            SFlag::S_IFREG => Ok(Some(stat)),
            SFlag::S_IFLNK => Ok(None),
            _ => Err(not_regular(&place.path)),
        },
        Err(Errno::ENOENT) => Ok(None),
        Err(e) => Err(from_errno("stat", &place.path, e)),
    }
}

/// One lock per path being replaced, so a patch's read, check and commit are not interleaved
/// with another replacement of the same file.
#[derive(Default)]
pub(crate) struct Locks {
    held: Mutex<HashMap<PathBuf, Weak<Mutex<()>>>>,
}

impl Locks {
    async fn acquire(&self, path: &Path) -> OwnedMutexGuard<()> {
        let lock = {
            let mut held = self.held.lock().await;
            // A lock nobody holds any more is dropped from the table.
            held.retain(|_, lock| lock.strong_count() > 0);
            if let Some(lock) = held.get(path).and_then(Weak::upgrade) {
                lock
            } else {
                let lock = Arc::new(Mutex::new(()));
                held.insert(path.to_path_buf(), Arc::downgrade(&lock));
                lock
            }
        };
        lock.lock_owned().await
    }
}

/// What the kernel says of an open file that moves when its content does: its size and the times of
/// its last modification and change. Other things move the last one too.
#[derive(PartialEq, Eq)]
struct Look {
    size: u64,
    modified: (i64, i64),
    changed: (i64, i64),
}

impl Look {
    /// Looks at the file. On a filesystem with multigrain timestamps (Linux 6.13 and later: ext4,
    /// tmpfs and an overlay of them), a change after a look never falls in the same tick as what
    /// the look saw.
    fn at(file: &std::fs::File) -> io::Result<Self> {
        let metadata = file.metadata()?;
        Ok(Self {
            size: metadata.len(),
            modified: (metadata.mtime(), metadata.mtime_nsec()),
            changed: (metadata.ctime(), metadata.ctime_nsec()),
        })
    }
}

/// An open file, read from its start to its end.
struct Reading {
    file: std::fs::File,
    path: PathBuf,
    /// The file before its first byte was read.
    before: Look,
    /// The bytes read so far: how many, and their sum.
    length: u64,
    sum: DefaultHasher,
}

impl Reading {
    fn open(place: Place) -> Result<Self, Error> {
        let file = open_regular(&place)?;
        let before = Look::at(&file).map_err(|e| Error::from_io("stat", &place.path, e))?;
        Ok(Self {
            file,
            path: place.path,
            before,
            length: 0,
            sum: DefaultHasher::new(),
        })
    }

    /// The next chunk, or `None` at the end of a file that held one content while it was read.
    fn chunk(&mut self) -> Result<Option<Vec<u8>>, Error> {
        let chunk = piece(&self.file, READ_SIZE as u64)
            .map_err(|e| Error::from_io("read", &self.path, e))?;
        if !chunk.is_empty() {
            self.length += chunk.len() as u64;
            self.sum.write(&chunk);
            return Ok(Some(chunk));
        }
        match self.whole() {
            Ok(true) => Ok(None),
            Ok(false) => Err(Error::Changed(self.path.display().to_string())),
            Err(e) => Err(Error::from_io("read", &self.path, e)),
        }
    }

    /// Whether what was read is what the file held when its end was reached. A file that looks as it
    /// did before the first byte did not change. One that does not is read a second time: bytes that
    /// are the same before and after the moment the end was reached were the file's at that moment.
    /// So a file that only grew behind the end, or whose mode or name changed, is whole.
    fn whole(&self) -> io::Result<bool> {
        if Look::at(&self.file)? == self.before {
            return Ok(true);
        }
        (&self.file).rewind()?;
        let mut sum = DefaultHasher::new();
        let mut left = self.length;
        while left > 0 {
            let again = piece(&self.file, left.min(READ_SIZE as u64))?;
            if again.is_empty() {
                return Ok(false);
            }
            left -= again.len() as u64;
            sum.write(&again);
        }
        Ok(sum.finish() == self.sum.finish())
    }
}

/// The next `size` bytes of the file, fewer only at its end, so that two readings of one content
/// fall into the same pieces.
fn piece(file: &std::fs::File, size: u64) -> io::Result<Vec<u8>> {
    let mut piece = Vec::with_capacity(size as usize);
    file.take(size).read_to_end(&mut piece)?;
    Ok(piece)
}

/// A file open for reading in chunks. It is read one chunk ahead of what it answers, so the last
/// chunk, which is the only one of a small file, is answered once the file is known to have held one
/// content.
pub(crate) struct Reader {
    /// `None` once the end was reached.
    reading: Option<Reading>,
    ahead: Option<Vec<u8>>,
}

impl Reader {
    /// Open a regular file under `root`, following no link at any component of its path.
    pub(crate) async fn open(root: &Path, path: &str) -> Result<Self, Error> {
        let (root, path) = (root.to_owned(), path.to_owned());
        let reading = blocking(move || Reading::open(place(&root, &path, Parents::Existing)?));
        let mut reader = Self {
            reading: Some(reading.await?),
            ahead: None,
        };
        reader.next().await?;
        Ok(reader)
    }

    /// The next chunk, or `None` at the end of the file.
    pub(crate) async fn next(&mut self) -> Result<Option<Vec<u8>>, Error> {
        let following = match self.reading.take() {
            None => None,
            Some(mut reading) => {
                let (reading, chunk) = blocking(move || {
                    let chunk = reading.chunk()?;
                    Ok((reading, chunk))
                })
                .await?;
                if chunk.is_some() {
                    self.reading = Some(reading);
                }
                chunk
            }
        };
        Ok(std::mem::replace(&mut self.ahead, following))
    }
}

/// The owner and group a write gives the file it writes.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct Owner {
    uid: u32,
    gid: u32,
}

impl Owner {
    /// The owner a request names, if it names one. `u32::MAX` is what chown reads as no change,
    /// so a request that names it is refused rather than leaving the owner as it was.
    pub(crate) fn of(ids: Option<Ids>) -> Result<Option<Self>, Error> {
        match ids {
            None => Ok(None),
            Some(Ids { uid, gid }) if uid == u32::MAX || gid == u32::MAX => Err(Error::Invalid(
                format!("the owner {uid}:{gid} names {}, which is no id", u32::MAX),
            )),
            Some(Ids { uid, gid }) => Ok(Some(Self { uid, gid })),
        }
    }
}

/// New content for a file, written beside it and renamed over it on commit. Dropped uncommitted,
/// it removes what it wrote, so the path holds the old content or the whole new one.
struct Replacement {
    file: File,
    temp: OsString,
    place: Place,
    committed: bool,
}

impl Replacement {
    /// Start a replacement of the place's file. The new content gets `owner` when it is given;
    /// otherwise a regular file that is there keeps its owner and group. Such a file keeps its
    /// mode, without the set-user-ID and set-group-ID bits when `owner` is given: they were set
    /// for the old owner. Both are set on the open file before any content is written; a link
    /// there is replaced, and a new file gets the mode a plain create gives.
    fn create(place: Place, owner: Option<Owner>) -> Result<Self, Error> {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let old = current(&place)?;
        let kept = if owner.is_some() { 0o1777 } else { 0o7777 };
        let temp = OsString::from(format!(
            ".mica-{:x}-{:x}",
            std::process::id(),
            COUNTER.fetch_add(1, Ordering::Relaxed)
        ));
        let fd = nix::fcntl::openat(
            place.dir.as_ref(),
            temp.as_os_str(),
            OFlag::O_WRONLY | OFlag::O_CREAT | OFlag::O_EXCL | OFlag::O_NOFOLLOW | OFlag::O_CLOEXEC,
            Mode::from_bits_truncate(if old.is_some() { 0o600 } else { 0o666 }),
        )
        .map_err(|e| from_errno("create", &place.path.with_file_name(&temp), e))?;
        let replacement = Self {
            file: File::from_std(std::fs::File::from(fd)),
            temp,
            place,
            committed: false,
        };
        let owner = owner.or_else(|| {
            old.as_ref().map(|old| Owner {
                uid: old.st_uid,
                gid: old.st_gid,
            })
        });
        if let Some(Owner { uid, gid }) = owner {
            // The owner first: changing it clears set-id bits, which the mode then sets.
            let temp = replacement.place.path.with_file_name(&replacement.temp);
            nix::unistd::fchown(
                &replacement.file,
                Some(nix::unistd::Uid::from_raw(uid)),
                Some(nix::unistd::Gid::from_raw(gid)),
            )
            .map_err(|e| from_errno("set the owner of", &temp, e))?;
        }
        if let Some(old) = old {
            let temp = replacement.place.path.with_file_name(&replacement.temp);
            nix::sys::stat::fchmod(
                &replacement.file,
                Mode::from_bits_truncate(old.st_mode & kept),
            )
            .map_err(|e| from_errno("set the mode of", &temp, e))?;
        }
        Ok(replacement)
    }

    async fn write(&mut self, piece: &[u8]) -> Result<(), Error> {
        self.file
            .write_all(piece)
            .await
            .map_err(|e| Error::from_io("write", &self.place.path, e))
    }

    async fn commit(mut self) -> Result<(), Error> {
        self.file
            .sync_all()
            .await
            .map_err(|e| Error::from_io("sync", &self.place.path, e))?;
        let (dir, temp, name, path) = (
            Arc::clone(&self.place.dir),
            self.temp.clone(),
            self.place.name.clone(),
            self.place.path.clone(),
        );
        blocking(move || {
            // Renamed in the directory the walk opened, so a link planted on the path since
            // redirects nothing, and a link at the name is replaced, never followed.
            nix::fcntl::renameat(
                dir.as_ref(),
                temp.as_os_str(),
                dir.as_ref(),
                name.as_os_str(),
            )
            .map_err(|e| from_errno("replace", &path, e))?;
            // The new content is in place. Syncing the directory only makes the rename durable, so
            // a failure there is not reported as a failed write.
            let _ = nix::unistd::fsync(dir.as_ref());
            Ok(())
        })
        .await?;
        self.committed = true;
        Ok(())
    }
}

impl Drop for Replacement {
    fn drop(&mut self) {
        if !self.committed {
            // Nothing to report to: the temporary file is the only thing left behind.
            let _ = nix::unistd::unlinkat(
                self.place.dir.as_ref(),
                self.temp.as_os_str(),
                UnlinkatFlags::NoRemoveDir,
            );
        }
    }
}

/// A write of a whole file that arrives in chunks.
pub(crate) struct Upload {
    replacement: Replacement,
    hasher: Hasher,
}

impl Upload {
    /// Begin a write to `path`, creating the directories of it that are missing, given to `owner`
    /// as the file is when there is one; the file holds its old content until `finish`.
    pub(crate) async fn begin(
        root: &Path,
        path: &str,
        owner: Option<Owner>,
    ) -> Result<Self, Error> {
        let (root, path) = (root.to_owned(), path.to_owned());
        let replacement = blocking(move || {
            Replacement::create(place(&root, &path, Parents::Create(owner))?, owner)
        })
        .await?;
        Ok(Self {
            replacement,
            hasher: Hasher::new(),
        })
    }

    /// Add the next chunk of content.
    pub(crate) async fn chunk(&mut self, piece: &[u8]) -> Result<(), Error> {
        self.hasher.update(piece);
        self.replacement.write(piece).await
    }

    /// Replace the file with the content received, if it matches the digest the client sent.
    pub(crate) async fn finish(self, locks: &Locks, declared: &str) -> Result<(), Error> {
        let declared = Digest::parse(declared)?;
        let received = self.hasher.finish();
        if received != declared {
            return Err(Error::DigestMismatch(format!(
                "the client sent {}, the agent received {}",
                declared.as_str(),
                received.as_str()
            )));
        }
        let _held = locks.acquire(&self.replacement.place.key).await;
        self.replacement.commit().await
    }
}

/// Apply a unified diff to the file if it is at `base`, giving it to `owner` when there is one;
/// succeed without a change if it is at `expected` already.
pub(crate) async fn patch(
    locks: &Locks,
    root: &Path,
    path: &str,
    base: &str,
    expected: &str,
    diff: &[u8],
    owner: Option<Owner>,
) -> Result<PatchOutcome, Error> {
    let (base, expected) = (Digest::parse(base)?, Digest::parse(expected)?);
    let (root, path) = (root.to_owned(), path.to_owned());
    let target = blocking(move || place(&root, &path, Parents::Existing)).await?;
    // Held from the read to the commit: the file cannot change between the check and the rename.
    let _held = locks.acquire(&target.key).await;
    let (target, file) = blocking(move || {
        let file = open_regular(&target)?;
        Ok((target, File::from_std(file)))
    })
    .await?;
    let mut current = Vec::new();
    let mut file = file;
    file.read_to_end(&mut current)
        .await
        .map_err(|e| Error::from_io("read", &target.path, e))?;
    let found = Digest::of(&current);
    if found == expected {
        return Ok(PatchOutcome::AlreadyApplied);
    }
    if found != base {
        return Err(Error::PreconditionFailed(format!(
            "{} is at {}, neither the base {} nor the expected {}",
            target.path.display(),
            found.as_str(),
            base.as_str(),
            expected.as_str()
        )));
    }
    let diff = diffy::Patch::from_bytes(diff)
        .map_err(|e| Error::Invalid(format!("the patch does not parse: {e}")))?;
    let patched = diffy::apply_bytes(&current, &diff)
        .map_err(|e| Error::PreconditionFailed(format!("the patch does not apply: {e}")))?;
    let result = Digest::of(&patched);
    if result != expected {
        return Err(Error::PreconditionFailed(format!(
            "the patch produces {}, not the expected {}",
            result.as_str(),
            expected.as_str()
        )));
    }
    let mut replacement = blocking(move || Replacement::create(target, owner)).await?;
    replacement.write(&patched).await?;
    replacement.commit().await?;
    Ok(PatchOutcome::Applied)
}

/// Remove what `path` names: a file, a link, any other entry, or a directory that is empty. A link
/// at the name is removed itself, never followed, and one at another component is refused as the
/// walk refuses it. Nothing there is not found; a directory that holds anything is a failed
/// precondition and stays.
pub(crate) async fn remove(locks: &Locks, root: &Path, path: &str) -> Result<(), Error> {
    let (root, path) = (root.to_owned(), path.to_owned());
    let target = blocking(move || place(&root, &path, Parents::Existing)).await?;
    // Held so a write or a patch of the same path does not interleave with the removal.
    let _held = locks.acquire(&target.key).await;
    blocking(move || {
        let (dir, name, path) = (target.dir.as_ref(), target.name.as_os_str(), &target.path);
        let removed = match nix::unistd::unlinkat(dir, name, UnlinkatFlags::NoRemoveDir) {
            // unlink of a directory is EISDIR on Linux.
            Err(Errno::EISDIR) => nix::unistd::unlinkat(dir, name, UnlinkatFlags::RemoveDir),
            other => other,
        };
        match removed {
            Ok(()) => {}
            Err(Errno::ENOENT) => return Err(Error::NotFound(path.display().to_string())),
            Err(Errno::ENOTEMPTY | Errno::EEXIST) => {
                return Err(Error::PreconditionFailed(format!(
                    "{} is a directory that is not empty",
                    path.display()
                )));
            }
            Err(e) => return Err(from_errno("remove", path, e)),
        }
        // The entry is gone. Syncing the directory only makes that durable, so a failure there
        // is not reported as a failed removal.
        let _ = nix::unistd::fsync(dir);
        Ok(())
    })
    .await
}

/// The directory `path` names under `root`, every link followed without leaving the root, as a
/// path the agent opens, and the descriptor that keeps it open. Under `/` it is `path` itself.
fn reach(root: &Path, path: &Path) -> Result<(PathBuf, Option<OwnedFd>), Error> {
    if root == Path::new("/") {
        return Ok((path.to_path_buf(), None));
    }
    let opened = nix::fcntl::open(root, DIRECTORY, Mode::empty())
        .map_err(|e| from_errno("open", Path::new("/"), e))?;
    let inner = path.strip_prefix("/").unwrap_or(path);
    let inner = if inner.as_os_str().is_empty() {
        Path::new(".")
    } else {
        inner
    };
    let how = OpenHow::new()
        .flags(OFlag::O_PATH | OFlag::O_CLOEXEC)
        .resolve(ResolveFlag::RESOLVE_IN_ROOT | ResolveFlag::RESOLVE_NO_MAGICLINKS);
    let fd = nix::fcntl::openat2(&opened, inner, how).map_err(|e| from_errno("open", path, e))?;
    let reached = PathBuf::from(format!("/proc/self/fd/{}", fd.as_raw_fd()));
    Ok((reached, Some(fd)))
}

/// `path`, a path under `reached`, as the request's `shown` names that directory.
fn shown_as(path: &Path, reached: &Path, shown: &Path) -> PathBuf {
    path.strip_prefix(reached)
        .map_or_else(|_| path.to_path_buf(), |rest| shown.join(rest))
}

/// The entries of a directory under `root`, sorted by path. An entry that vanishes while the
/// directory is read is left out.
pub(crate) async fn list(root: &Path, path: &str) -> Result<Vec<FileEntry>, Error> {
    let dir = absolute(path)?.to_path_buf();
    let root = root.to_owned();
    blocking(move || {
        let (reached, _held) = reach(&root, &dir)?;
        let mut entries = Vec::new();
        for entry in fs::read_dir(&reached).map_err(|e| Error::from_io("list", &dir, e))? {
            let entry = entry.map_err(|e| Error::from_io("list", &dir, e))?;
            let path = entry.path();
            match entry_of(&path, &shown_as(&path, &reached, &dir)) {
                Ok(found) => entries.push(found),
                Err(e) if e.kind() == io::ErrorKind::NotFound => {}
                Err(e) => return Err(Error::from_io("stat", &path, e)),
            }
        }
        entries.sort_by(|a, b| a.path.cmp(&b.path));
        Ok(entries)
    })
    .await
}

/// The matcher of a Search pattern: globset with a literal separator, so a star stays within a
/// path segment.
fn matcher(pattern: &str) -> Result<GlobMatcher, Error> {
    Ok(GlobBuilder::new(pattern)
        .literal_separator(true)
        .build()
        .map_err(|e| Error::Invalid(format!("pattern {pattern:?}: {e}")))?
        .compile_matcher())
}

/// The entries under a directory under `within` whose path relative to it matches the glob, sorted
/// by path.
pub(crate) async fn search(
    within: &Path,
    path: &str,
    pattern: &str,
) -> Result<Vec<FileEntry>, Error> {
    let shown = absolute(path)?.to_path_buf();
    let within = within.to_owned();
    let glob = matcher(pattern)?;
    blocking(move || {
        let (root, _held) = reach(&within, &shown)?;
        let mut matches = Vec::new();
        let mut pending = vec![root.clone()];
        while let Some(dir) = pending.pop() {
            let read = match fs::read_dir(&dir) {
                Ok(read) => read,
                // Only the directory searched must be readable; one deeper down is skipped.
                Err(_) if dir != root => continue,
                Err(e) => return Err(Error::from_io("search", &shown, e)),
            };
            for entry in read.flatten() {
                let path = entry.path();
                let is_dir = entry.file_type().is_ok_and(|kind| kind.is_dir());
                if path.strip_prefix(&root).is_ok_and(|rel| glob.is_match(rel))
                    && let Ok(found) = entry_of(&path, &shown_as(&path, &root, &shown))
                {
                    matches.push(found);
                }
                if is_dir {
                    pending.push(path);
                }
            }
        }
        matches.sort_by(|a, b| a.path.cmp(&b.path));
        Ok(matches)
    })
    .await
}

/// The entry at `path`, named `shown` in the answer.
fn entry_of(path: &Path, shown: &Path) -> io::Result<FileEntry> {
    let metadata = fs::symlink_metadata(path)?;
    let kind = if metadata.is_file() {
        EntryKind::File
    } else if metadata.is_dir() {
        EntryKind::Directory
    } else if metadata.is_symlink() {
        EntryKind::Symlink
    } else {
        EntryKind::Other
    };
    Ok(FileEntry {
        path: shown.to_string_lossy().into_owned(),
        kind: kind.into(),
        size: metadata.len(),
    })
}

async fn blocking<T: Send + 'static>(
    work: impl FnOnce() -> Result<T, Error> + Send + 'static,
) -> Result<T, Error> {
    tokio::task::spawn_blocking(work)
        .await
        .unwrap_or_else(|_| unreachable!("a blocking file task panicked"))
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A file of one chunk is answered only when it is known to have held one content, so the one
    /// that changed is an error with nothing before it.
    #[tokio::test]
    async fn a_change_of_a_small_file_is_known_before_its_first_chunk() {
        let dir = tempfile::tempdir().unwrap();
        let file = dir.path().join("small");
        for (new, whole) in [("old", true), ("older", true), ("new", false), ("", false)] {
            fs::write(&file, "old").unwrap();
            let mut reader = Reader::open(dir.path(), "/small").await.unwrap();
            fs::write(&file, new).unwrap();
            match reader.next().await {
                Ok(first) => {
                    let mut content = first.unwrap();
                    while let Some(chunk) = reader.next().await.unwrap() {
                        content.extend(chunk);
                    }
                    assert!(whole && content == new.as_bytes(), "{new:?}: {content:?}");
                }
                Err(Error::Changed(path)) => assert!(!whole && path == "/small", "{new:?}"),
                Err(e) => panic!("{new:?}: {e}"),
            }
        }
    }

    /// The cases the in-memory Guest of the daemon is held to as well: one copy of this file is
    /// there, and `make test` fails unless the two are the same file.
    const CASES: &str = include_str!("../testdata/glob_cases.tsv");

    fn paths(column: &str) -> Vec<&str> {
        column.split('|').filter(|p| !p.is_empty()).collect()
    }

    #[test]
    fn the_glob_matches_what_the_cases_say() {
        let mut checked = 0;
        for line in CASES
            .lines()
            .filter(|l| !l.starts_with('#') && !l.is_empty())
        {
            let columns: Vec<&str> = line.split('\t').collect();
            assert_eq!(columns.len(), 4, "a case has four columns: {line:?}");
            let (name, pattern) = (columns[0], columns[1]);
            if columns[2] == "!" {
                assert!(matcher(pattern).is_err(), "{name}: {pattern:?} is refused");
                checked += 1;
                continue;
            }
            let glob = matcher(pattern).unwrap_or_else(|e| panic!("{name}: {pattern:?}: {e:?}"));
            for found in paths(columns[2]) {
                assert!(
                    glob.is_match(found),
                    "{name}: {pattern:?} matches {found:?}"
                );
            }
            for missed in paths(columns[3]) {
                assert!(
                    !glob.is_match(missed),
                    "{name}: {pattern:?} does not match {missed:?}"
                );
            }
            checked += 1;
        }
        assert!(checked >= 50, "the cases were read: {checked}");
    }
}
