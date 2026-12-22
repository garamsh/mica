//! The reaper of a Pod whose containers share one PID namespace (ADR 0193 item 2): PID 1 of that
//! namespace, which reaps what its processes orphan.
//!
//! It is the agent's own binary run again as [`REAPER`], so it keeps none of the memory the agent
//! had: the agent forks, and the child closes every descriptor, resets its signals and execs the
//! binary with an empty environment. The new image moves into an empty directory no one may write
//! to, drops every capability, sets `no_new_privs`, becomes `nobody` and is not dumpable, so a
//! process of its namespace without `CAP_SYS_PTRACE` reaches neither its root nor its memory.
//! It writes a byte to [`READY`] once it has, which the agent waits for, so a reaper that fails is
//! a failed boot step and not a namespace no container can start in. No container exists while it
//! starts, so none sees it before it is done.

use std::ffi::{CString, OsStr};
use std::io;
use std::os::fd::{AsFd, AsRawFd, BorrowedFd, OwnedFd};
use std::os::unix::ffi::OsStrExt;
use std::path::Path;
use std::time::Duration;

use nix::errno::Errno;
use nix::fcntl::OFlag;
use nix::poll::{PollFd, PollFlags, PollTimeout, poll};
use nix::sched::{CloneFlags, unshare};
use nix::sys::stat::Mode;
use nix::sys::wait::{WaitPidFlag, waitpid};
use nix::unistd::{
    ForkResult, Gid, Pid, Uid, chdir, chroot, fork, setgroups, setresgid, setresuid,
};

/// The name the reaper runs under, its first argument; the binary's `main` takes it as the mode.
pub const REAPER: &str = "mica-reaper";

/// The descriptor the reaper reports on: it writes one byte there once it has given up its
/// privileges.
const READY: i32 = 3;
/// How long the agent waits for the reaper to report.
const READY_WAIT_MS: u16 = 10_000;

/// `nobody`, the user and group the reaper runs as.
const NOBODY: u32 = 65_534;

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

/// Start the reaper, PID 1 of a new PID namespace, and answer its process ID and that namespace
/// once it has given up its privileges; a reaper that ends first, or does not report in time, is
/// an error. It runs `exe`, the agent's binary (`/proc/self/exe` in the guest), with the arguments
/// [`REAPER`], `root` (the empty directory it moves into) and `rest`, which a test's own binary
/// takes as the filter that runs its reaper.
#[expect(
    unsafe_code,
    reason = "the reaper is forked from the threaded agent, and the child may only make system calls"
)]
pub fn start_reaper(exe: &Path, root: &Path, rest: &[&str]) -> io::Result<(Pid, OwnedFd)> {
    let exe = CString::new(exe.as_os_str().as_bytes())?;
    let mut args = vec![
        CString::new(REAPER)?,
        CString::new(root.as_os_str().as_bytes())?,
    ];
    for arg in rest {
        args.push(CString::new(*arg)?);
    }
    let (ready, report) = nix::unistd::pipe2(OFlag::O_CLOEXEC)?;
    // The thread's namespace for its children changes, and the thread ends with the fork.
    let started = std::thread::spawn(move || -> io::Result<(Pid, OwnedFd)> {
        let mut argv: Vec<*const nix::libc::c_char> = args.iter().map(|arg| arg.as_ptr()).collect();
        argv.push(std::ptr::null());
        let env = [std::ptr::null::<nix::libc::c_char>()];
        unshare(CloneFlags::CLONE_NEWPID)?;
        // SAFETY: the child makes only system calls on values made before the fork, and never
        // returns: it allocates nothing, takes no lock and runs no destructor.
        match unsafe { fork() }? {
            // SAFETY: as above; `argv` and `env` end with a null pointer.
            ForkResult::Child => unsafe { exec_reaper(&exe, &argv, &env, report.as_raw_fd()) },
            ForkResult::Parent { child } => {
                drop(report);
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
    .map_err(|_| io::Error::other("the thread starting the reaper panicked"))??;
    await_ready(&ready)?;
    Ok(started)
}

/// Wait for the reaper's byte on `ready`: the end of the pipe, its every writer closed, is a
/// reaper that ended before it gave up its privileges.
fn await_ready(ready: &OwnedFd) -> io::Result<()> {
    let mut polled = [PollFd::new(ready.as_fd(), PollFlags::POLLIN)];
    if poll(&mut polled, PollTimeout::from(READY_WAIT_MS))? == 0 {
        return Err(io::Error::new(
            io::ErrorKind::TimedOut,
            "the reaper did not report that it gave up its privileges",
        ));
    }
    let mut byte = [0_u8; 1];
    match nix::unistd::read(ready, &mut byte)? {
        1 => Ok(()),
        _ => Err(io::Error::other(
            "the reaper ended before it gave up its privileges",
        )),
    }
}

/// In the forked child: close every descriptor but `report`, which becomes [`READY`], give every
/// signal its default action, unblock them all, and exec the reaper, or end.
///
/// # Safety
///
/// It runs in a child forked from a threaded process, and `argv` and `env` end with a null
/// pointer.
#[expect(
    unsafe_code,
    reason = "the forked child calls the C library's system call wrappers directly"
)]
unsafe fn exec_reaper(
    exe: &CString,
    argv: &[*const nix::libc::c_char],
    env: &[*const nix::libc::c_char],
    report: i32,
) -> ! {
    use nix::libc;
    // SAFETY: each call is a system call on values made before the fork.
    unsafe {
        // A descriptor `dup2` makes is kept across the exec; one already at its number keeps its
        // close-on-exec flag, which is cleared.
        let kept = if report == READY {
            libc::fcntl(READY, libc::F_SETFD, 0)
        } else {
            libc::dup2(report, READY)
        };
        if kept < 0 {
            libc::_exit(127);
        }
        let ready = u32::try_from(READY).unwrap_or(3);
        libc::syscall(libc::SYS_close_range, 0_u32, ready - 1, 0_u32);
        libc::syscall(libc::SYS_close_range, ready + 1, u32::MAX, 0_u32);
        let mut none: libc::sigset_t = std::mem::zeroed();
        libc::sigemptyset(&raw mut none);
        libc::sigprocmask(libc::SIG_SETMASK, &raw const none, std::ptr::null_mut());
        for signal in 1..libc::SIGRTMAX() {
            libc::signal(signal, libc::SIG_DFL);
        }
        libc::execve(exe.as_ptr(), argv.as_ptr(), env.as_ptr());
        libc::_exit(127)
    }
}

/// The reaper's life, which the binary's `main` runs when it starts as [`REAPER`]: give up every
/// privilege in the root its second argument names, report on [`READY`], then reap until the
/// guest ends. It ends at once where giving one up fails.
#[expect(
    unsafe_code,
    reason = "the report descriptor is inherited by number from the agent"
)]
pub fn run_reaper() -> ! {
    let root = std::env::args_os().nth(1).unwrap_or_default();
    if harden(Path::new(&root)).is_err() {
        std::process::exit(1);
    }
    // SAFETY: the agent left the pipe's write end at this number, and nothing else closes it.
    let report = unsafe { BorrowedFd::borrow_raw(READY) };
    if nix::unistd::write(report, b"1").is_err() {
        std::process::exit(1);
    }
    let _ = nix::unistd::close(READY);
    loop {
        // With no child to wait for, the wait fails at once; the next orphan comes later.
        if let Err(Errno::ECHILD) = waitpid(None::<Pid>, Some(WaitPidFlag::__WALL)) {
            std::thread::sleep(Duration::from_secs(1));
        }
    }
}

/// Move into `root` and give up every privilege: every capability, set-user-ID gains, root and
/// the dumpable state.
#[expect(
    unsafe_code,
    reason = "the bounding and ambient sets and capset have no safe wrapper in a dependency"
)]
fn harden(root: &Path) -> io::Result<()> {
    if root.as_os_str() == OsStr::new("") {
        return Err(io::Error::other("no root"));
    }
    chroot(root)?;
    chdir("/")?;
    for number in 0..64 {
        // SAFETY: plain integers. A number above the kernel's last capability fails, and drops
        // nothing there is to drop.
        unsafe { nix::libc::prctl(nix::libc::PR_CAPBSET_DROP, number, 0, 0, 0) };
    }
    // SAFETY: plain integers.
    let cleared = unsafe {
        nix::libc::prctl(
            nix::libc::PR_CAP_AMBIENT,
            nix::libc::PR_CAP_AMBIENT_CLEAR_ALL,
            0,
            0,
            0,
        )
    };
    Errno::result(cleared)?;
    nix::sys::prctl::set_no_new_privs()?;
    setgroups(&[])?;
    let (gid, uid) = (Gid::from_raw(NOBODY), Uid::from_raw(NOBODY));
    setresgid(gid, gid, gid)?;
    setresuid(uid, uid, uid)?;
    let mut header = CapHeader {
        version: LINUX_CAPABILITY_VERSION_3,
        pid: 0,
    };
    let empty = [CapData {
        effective: 0,
        permitted: 0,
        inheritable: 0,
    }; 2];
    // SAFETY: the header and the two data words live through the call, which reads them.
    let set = unsafe { nix::libc::syscall(nix::libc::SYS_capset, &raw mut header, empty.as_ptr()) };
    Errno::result(set)?;
    nix::sys::prctl::set_dumpable(false)?;
    Ok(())
}
