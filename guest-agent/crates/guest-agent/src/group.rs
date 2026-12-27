//! A command's process group, held by a pidfd of the process that leads it.
//!
//! A group is named by its leader's process ID, which the kernel gives to another once the group is
//! empty. The pidfd names the group that was, so a signal through it reaches no later one.

use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
use std::ptr;

use nix::errno::Errno;
use nix::libc;
use nix::sys::signal::Signal;
use nix::unistd::{Pid, getpgid};

pub(crate) struct Group {
    id: Pid,
    leader: OwnedFd,
}

impl Group {
    /// The group `leader` leads. The caller has not reaped `leader`, so the ID is still its own.
    pub(crate) fn of(leader: Pid) -> Result<Self, Errno> {
        Ok(Self {
            id: leader,
            leader: pidfd(leader)?,
        })
    }

    /// Signal every process of the group, or with no signal ask whether it has one. An empty group
    /// is `ESRCH`.
    pub(crate) fn signal(&self, signal: Option<Signal>) -> Result<(), Errno> {
        signal_group_of(&self.leader, signal)
    }

    /// Whether the running process `member` is still in the group.
    pub(crate) fn holds(&self, member: Pid) -> bool {
        getpgid(Some(member)) == Ok(self.id)
    }
}

/// Whether the kernel signals a group through a pidfd, which it does from Linux 6.9 on.
pub(crate) fn supported() -> bool {
    // This process leads no group when another started it in its own, and the answer is then that
    // the group is empty; a kernel without the flag refuses the call as invalid.
    pidfd(Pid::this())
        .is_ok_and(|own| matches!(signal_group_of(&own, None), Ok(()) | Err(Errno::ESRCH)))
}

fn pidfd(pid: Pid) -> Result<OwnedFd, Errno> {
    #[expect(unsafe_code, reason = "pidfd_open has no safe wrapper in a dependency")]
    // SAFETY: the call takes two integers and touches no memory of the caller's.
    let opened = unsafe { libc::syscall(libc::SYS_pidfd_open, pid.as_raw(), 0) };
    let opened = Errno::result(opened)?;
    let opened = i32::try_from(opened).map_err(|_| Errno::EOVERFLOW)?;
    #[expect(unsafe_code, reason = "a system call answers a bare descriptor")]
    // SAFETY: the call returned this descriptor just now, and nothing else owns it.
    let owned = unsafe { OwnedFd::from_raw_fd(opened) };
    Ok(owned)
}

fn signal_group_of(leader: &OwnedFd, signal: Option<Signal>) -> Result<(), Errno> {
    let number = signal.map_or(0, |signal| signal as libc::c_int);
    #[expect(
        unsafe_code,
        reason = "pidfd_send_signal with a flag has no safe wrapper in a dependency"
    )]
    // SAFETY: the descriptor is open for the call, and a null siginfo has the kernel fill its own.
    let sent = unsafe {
        libc::syscall(
            libc::SYS_pidfd_send_signal,
            leader.as_raw_fd(),
            number,
            ptr::null::<libc::siginfo_t>(),
            libc::PIDFD_SIGNAL_PROCESS_GROUP,
        )
    };
    Errno::result(sent).map(drop)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io;
    use std::os::unix::fs::MetadataExt;
    use std::os::unix::process::CommandExt;
    use std::process::{Child, Command};

    /// Whether the caller is root and so goes on. Otherwise it runs the test `name` alone under
    /// sudo, requires that to have passed, and reports that the caller is done.
    fn root_or_rerun(name: &str) -> io::Result<bool> {
        // The owner of /proc/self is the user the process runs as.
        if std::fs::metadata("/proc/self")?.uid() == 0 {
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

    fn leading_a_group() -> io::Result<Child> {
        Command::new("sleep").arg("30").process_group(0).spawn()
    }

    fn id_of(child: &Child) -> io::Result<i32> {
        i32::try_from(child.id()).map_err(io::Error::other)
    }

    /// A group that took the number of an emptied one is not reached through it. The test hands the
    /// number out again itself, which takes root.
    #[test]
    fn a_group_that_inherited_the_number_is_not_signalled() -> io::Result<()> {
        if !root_or_rerun("a_group_that_inherited_the_number_is_not_signalled")? {
            return Ok(());
        }
        // Another process of the host may take the number first, so try again with a new one.
        for _ in 0..50 {
            let mut first = leading_a_group()?;
            let number = id_of(&first)?;
            let group = Group::of(Pid::from_raw(number))?;
            group.signal(None)?;
            first.kill()?;
            first.wait()?;
            assert_eq!(group.signal(None), Err(Errno::ESRCH));

            std::fs::write("/proc/sys/kernel/ns_last_pid", (number - 1).to_string())?;
            let mut second = leading_a_group()?;
            if id_of(&second)? == number {
                let sent = group.signal(Some(Signal::SIGKILL));
                let running = second.try_wait()?.is_none();
                second.kill()?;
                second.wait()?;
                assert_eq!(sent, Err(Errno::ESRCH));
                assert!(running, "the later group was reached");
                return Ok(());
            }
            second.kill()?;
            second.wait()?;
        }
        Err(io::Error::other("the number was not handed out again"))
    }
}
