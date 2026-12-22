//! The pseudo-terminal a command runs on when its exec asks for one: the agent holds the
//! terminal's primary side, and the command gets the secondary side as its standard streams and
//! its controlling terminal.

use std::io;
use std::os::fd::{AsFd, AsRawFd, BorrowedFd, OwnedFd};
use std::os::unix::process::CommandExt;
use std::process::Stdio;

use nix::errno::Errno;
use nix::fcntl::{OFlag, open};
use nix::pty::{PtyMaster, Winsize, grantpt, posix_openpt, ptsname_r, unlockpt};
use nix::sys::stat::Mode;
use nix::unistd::{Uid, fchown, setsid};
use tokio::io::Interest;
use tokio::io::unix::AsyncFd;
use tokio::process::Command;

use crate::error::Error;
use crate::v1alpha1::TerminalSize;

nix::ioctl_write_ptr_bad!(set_window_size, nix::libc::TIOCSWINSZ, Winsize);
nix::ioctl_write_int_bad!(set_controlling_terminal, nix::libc::TIOCSCTTY);

/// The window size a request names, refused unless both figures are from 1 to 65535.
pub(crate) fn window(size: &TerminalSize) -> Result<Winsize, Error> {
    let figure = |name: &str, value: u32| {
        u16::try_from(value)
            .ok()
            .filter(|cells| *cells != 0)
            .ok_or_else(|| {
                Error::Invalid(format!(
                    "the terminal's {name} is {value}; it is 1 to 65535"
                ))
            })
    };
    Ok(Winsize {
        ws_row: figure("rows", size.rows)?,
        ws_col: figure("columns", size.columns)?,
        ws_xpixel: 0,
        ws_ypixel: 0,
    })
}

/// The agent's side of a command's pseudo-terminal: what the command writes is read from it, and
/// what is written to it is the command's input.
pub(crate) struct Terminal {
    primary: AsyncFd<PtyMaster>,
}

impl Terminal {
    /// A new pseudo-terminal of `size`, and its secondary side, given to `owner` when there is one.
    /// Both sides are closed on exec, so no other command inherits them.
    pub(crate) fn open(size: &Winsize, owner: Option<u32>) -> io::Result<(Self, OwnedFd)> {
        let primary =
            posix_openpt(OFlag::O_RDWR | OFlag::O_NOCTTY | OFlag::O_CLOEXEC | OFlag::O_NONBLOCK)?;
        grantpt(&primary)?;
        unlockpt(&primary)?;
        let name = ptsname_r(&primary)?;
        let secondary = open(
            name.as_str(),
            OFlag::O_RDWR | OFlag::O_NOCTTY | OFlag::O_CLOEXEC,
            Mode::empty(),
        )?;
        if let Some(uid) = owner {
            fchown(&secondary, Some(Uid::from_raw(uid)), None)?;
        }
        let terminal = Self {
            primary: register(primary)?,
        };
        terminal.resize(size)?;
        Ok((terminal, secondary))
    }

    /// Set the window size; the kernel tells the terminal's foreground process group with SIGWINCH.
    #[expect(unsafe_code, reason = "TIOCSWINSZ has no safe wrapper in a dependency")]
    pub(crate) fn resize(&self, size: &Winsize) -> io::Result<()> {
        // SAFETY: the descriptor is open for the call, and the pointer is to a `Winsize` that lives
        // through it, which is what the request reads.
        unsafe { set_window_size(self.primary.get_ref().as_raw_fd(), size) }
            .map(|_| ())
            .map_err(io::Error::from)
    }

    /// Read what the command wrote. Once every holder of the secondary side has closed it the
    /// kernel answers EIO, which ends the output like end of file.
    pub(crate) async fn read(&self, buf: &mut [u8]) -> io::Result<usize> {
        self.primary
            .async_io(Interest::READABLE, |primary| {
                nix::unistd::read(primary.as_fd(), buf).map_err(io::Error::from)
            })
            .await
            .or_else(|error| match error.raw_os_error() {
                Some(code) if code == Errno::EIO as i32 => Ok(0),
                _ => Err(error),
            })
    }

    /// Write input for the command, as much of `data` as the terminal takes now or once it can.
    pub(crate) async fn write(&self, data: &[u8]) -> io::Result<usize> {
        self.primary
            .async_io(Interest::WRITABLE, |primary| {
                nix::unistd::write(primary.as_fd(), data).map_err(io::Error::from)
            })
            .await
    }
}

impl AsFd for Terminal {
    fn as_fd(&self) -> BorrowedFd<'_> {
        self.primary.get_ref().as_fd()
    }
}

/// Register the primary side with the runtime, which reads and writes it when it is ready.
#[expect(
    unsafe_code,
    reason = "tokio registers a descriptor only through an unsafe call that the caller vouches for"
)]
fn register(primary: PtyMaster) -> io::Result<AsyncFd<PtyMaster>> {
    // SAFETY: `PtyMaster` owns its descriptor, closes it only when dropped and always returns the
    // same one, and the `AsyncFd` owns the `PtyMaster` for the whole of its life.
    unsafe { AsyncFd::register(primary) }.map_err(io::Error::from)
}

/// Give `command` the terminal's secondary side as its standard streams, and make it the
/// controlling terminal of a new session the command leads.
#[expect(
    unsafe_code,
    reason = "a controlling terminal is set in the child between fork and exec, which std has no safe call for"
)]
pub(crate) fn attach(command: &mut Command, secondary: &OwnedFd) -> io::Result<()> {
    command
        .stdin(Stdio::from(secondary.try_clone()?))
        .stdout(Stdio::from(secondary.try_clone()?))
        .stderr(Stdio::from(secondary.try_clone()?));
    // SAFETY: the closure runs in the forked child before it execs, after its standard streams
    // are the secondary side, and calls only setsid and the TIOCSCTTY ioctl on descriptor 0,
    // which allocate nothing and take no lock.
    unsafe {
        command.as_std_mut().pre_exec(|| {
            setsid()?;
            set_controlling_terminal(0, 0)?;
            Ok(())
        });
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn size(rows: u32, columns: u32) -> TerminalSize {
        TerminalSize { rows, columns }
    }

    #[test]
    fn a_window_takes_figures_from_one_to_65535() -> Result<(), Error> {
        let largest = window(&size(65535, 1))?;
        assert_eq!((largest.ws_row, largest.ws_col), (65535, 1));
        for wrong in [size(0, 80), size(24, 0), size(65536, 80), size(24, 70000)] {
            assert!(
                matches!(window(&wrong), Err(Error::Invalid(_))),
                "{}x{} was taken",
                wrong.rows,
                wrong.columns
            );
        }
        Ok(())
    }
}
