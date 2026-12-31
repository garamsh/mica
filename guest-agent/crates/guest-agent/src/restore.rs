//! What a restore needs of the Linux kernel: its random pool, which the agent refills, and its
//! wall clock, which the agent sets.

use std::fs::File;
use std::io::{self, Write};
use std::os::fd::AsRawFd;
use std::os::unix::fs::OpenOptionsExt;
use std::path::Path;

use nix::sys::time::{TimeSpec, TimeValLike};
use nix::time::{ClockId, clock_settime};

use crate::description::ENTROPY_BYTES;
use crate::mounts::resolve_within;
use crate::system::{Clock, Entropy, MachineIdentity};

/// `RNDADDENTROPY`, `_IOW('R', 0x03, int[2])` in the kernel's `include/uapi/linux/random.h`: the
/// size is that of the two integers that open `struct rand_pool_info`, not of what follows.
const RNDADDENTROPY: nix::sys::ioctl::ioctl_num_type = nix::request_code_write!(b'R', 0x03, 8);

nix::ioctl_write_ptr_bad!(rnd_add_entropy, RNDADDENTROPY, PoolInfo);
// `RNDRESEEDCRNG`, `_IO('R', 0x07)`.
nix::ioctl_none!(rnd_reseed_crng, b'R', 0x07);

/// `struct rand_pool_info` with room for the most entropy a catch-up carries.
#[repr(C)]
struct PoolInfo {
    /// The bits of entropy to count.
    entropy_count: i32,
    /// The bytes that follow.
    buf_size: i32,
    buf: [u8; 256],
}

/// The pool entry for `bytes`, counting every bit of them as entropy.
fn pool_info(bytes: &[u8]) -> io::Result<PoolInfo> {
    let refused = || io::Error::other("the entropy is not a size the kernel's pool call takes");
    if !ENTROPY_BYTES.contains(&bytes.len()) {
        return Err(refused());
    }
    let mut info = PoolInfo {
        entropy_count: i32::try_from(bytes.len() * 8).map_err(|_| refused())?,
        buf_size: i32::try_from(bytes.len()).map_err(|_| refused())?,
        buf: [0; 256],
    };
    info.buf[..bytes.len()].copy_from_slice(bytes);
    Ok(info)
}

/// Mixes into the pool with the `RNDADDENTROPY` and `RNDRESEEDCRNG` ioctls of `/dev/urandom`,
/// which need `CAP_SYS_ADMIN`.
#[derive(Debug, Default)]
pub struct LinuxEntropy;

#[expect(
    unsafe_code,
    reason = "the pool's ioctls have no safe wrapper in a dependency"
)]
fn ioctls(random: &File, info: &PoolInfo) -> nix::Result<()> {
    // SAFETY: `random` is an open file for the length of both calls, `info` is a `repr(C)` value
    // laid out as the kernel's `rand_pool_info` with `buf_size` valid bytes after the two
    // integers, and `RNDRESEEDCRNG` takes no argument.
    unsafe {
        rnd_add_entropy(random.as_raw_fd(), info)?;
        rnd_reseed_crng(random.as_raw_fd())?;
    }
    Ok(())
}

impl Entropy for LinuxEntropy {
    fn mix_and_reseed(&self, bytes: &[u8]) -> io::Result<()> {
        let info = pool_info(bytes)?;
        let random = File::options().write(true).open("/dev/urandom")?;
        ioctls(&random, &info).map_err(io::Error::from)
    }
}

/// Sets the kernel's hostname with `sethostname`, which needs `CAP_SYS_ADMIN`, and writes
/// `/etc/hostname` and `/etc/machine-id` of the root the agent has entered: the workload's, or its
/// own in a Pod-form guest.
#[derive(Debug, Default)]
pub struct LinuxIdentity;

impl MachineIdentity for LinuxIdentity {
    fn take(&self, hostname: &str, machine_id: &str) -> io::Result<()> {
        nix::unistd::sethostname(hostname).map_err(io::Error::from)?;
        let etc = Path::new("/etc");
        if !etc.is_dir() {
            return Ok(());
        }
        rewrite(&etc.join("hostname"), &format!("{hostname}\n"))?;
        replace(&etc.join("machine-id"), &format!("{machine_id}\n"))
    }
}

/// Gives the root of a container, which ran in the guest the snapshot was taken of, the machine ID
/// of this one. A root with no `/etc` has none, and one whose file is on something mounted there or
/// is read-only has what its image or its Pod gave it, which the snapshot's guest did not make.
pub(crate) fn take_machine_id(root: &Path, machine_id: &str) -> io::Result<()> {
    let etc = resolve_within(root, "/etc")?;
    if !etc.is_dir() {
        return Ok(());
    }
    match replace(&etc.join("machine-id"), &format!("{machine_id}\n")) {
        Err(error)
            if matches!(
                error.kind(),
                io::ErrorKind::ReadOnlyFilesystem | io::ErrorKind::ResourceBusy
            ) =>
        {
            Ok(())
        }
        done => done,
    }
}

/// Writes `content` into the file at `path` and not into a new one, since a container's root has
/// the file itself mounted and would keep the old one. A link, which may lead anywhere, is replaced.
pub(crate) fn rewrite(path: &Path, content: &str) -> io::Result<()> {
    if path.is_symlink() {
        std::fs::remove_file(path)?;
    }
    std::fs::write(path, content)
}

/// Writes `content` beside `path` and renames it over, so a reader sees the old file or the new
/// one, keeping a mode of 0444 as systemd gives `/etc/machine-id`.
fn replace(path: &Path, content: &str) -> io::Result<()> {
    let staged = path.with_extension("mica-new");
    let mut file = File::options()
        .write(true)
        .create(true)
        .truncate(true)
        .mode(0o444)
        .open(&staged)?;
    file.write_all(content.as_bytes())?;
    file.sync_all()?;
    std::fs::rename(&staged, path).inspect_err(|_| {
        let _ = std::fs::remove_file(&staged);
    })
}

/// Sets `CLOCK_REALTIME` with `clock_settime`, which needs `CAP_SYS_TIME`.
#[derive(Debug, Default)]
pub struct LinuxClock;

impl Clock for LinuxClock {
    fn set_realtime(&self, unix_nanos: i64) -> io::Result<()> {
        clock_settime(ClockId::CLOCK_REALTIME, TimeSpec::nanoseconds(unix_nanos))
            .map_err(io::Error::from)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_add_entropy_request_is_the_number_in_the_kernels_header() {
        // `_IOW('R', 0x03, int[2])` is 0x40085203, as `random.h` of Linux v6.12 gives it.
        assert_eq!(RNDADDENTROPY, 0x4008_5203);
    }

    #[test]
    fn the_pool_entry_is_laid_out_as_the_kernels_with_every_bit_counted() -> io::Result<()> {
        assert_eq!(std::mem::offset_of!(PoolInfo, buf), 8);
        let info = pool_info(&[7; 32])?;
        assert_eq!(info.entropy_count, 256);
        assert_eq!(info.buf_size, 32);
        assert_eq!(&info.buf[..32], &[7; 32]);
        assert_eq!(&info.buf[32..], &[0; 224]);
        Ok(())
    }

    #[test]
    fn a_rewritten_file_is_the_file_it_was_and_a_link_is_replaced() -> io::Result<()> {
        use std::fs;
        use std::os::unix::fs::MetadataExt;
        let dir = tempfile::tempdir()?;
        let (file, link) = (dir.path().join("hostname"), dir.path().join("link"));
        fs::write(&file, "the first computer's name\n")?;
        let was = fs::metadata(&file)?.ino();
        rewrite(&file, "ws-b\n")?;
        assert_eq!(fs::read_to_string(&file)?, "ws-b\n");
        assert_eq!(fs::metadata(&file)?.ino(), was);

        std::os::unix::fs::symlink(&file, &link)?;
        rewrite(&link, "of its own\n")?;
        assert_eq!(fs::read_to_string(&link)?, "of its own\n");
        assert_eq!(fs::read_to_string(&file)?, "ws-b\n");
        Ok(())
    }

    #[test]
    fn entropy_outside_the_sizes_a_catch_up_carries_is_refused() {
        assert!(pool_info(&[1; 31]).is_err());
        assert!(pool_info(&[1; 257]).is_err());
        assert!(pool_info(&[1; 256]).is_ok());
    }
}
