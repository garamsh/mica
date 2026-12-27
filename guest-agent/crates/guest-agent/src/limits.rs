//! The descriptors the agent may hold. It holds some for every command that runs, and for more
//! commands than the kernel's default leaves room for, so it raises its own limit and gives what it
//! starts the one it was started with.

use std::os::unix::process::CommandExt;
use std::process::Command;
use std::sync::OnceLock;

use nix::sys::resource::{Resource, getrlimit, rlim_t, setrlimit};

/// What the agent raises its limit to: the commands with a process group of their own of some
/// sixty roots, at five descriptors each.
const DESCRIPTORS: rlim_t = 65536;

/// The limits the agent was started with, once it has raised them.
static STARTED_WITH: OnceLock<Option<(rlim_t, rlim_t)>> = OnceLock::new();

/// Raise the descriptors this process may hold, once. Without the privilege to raise the hard
/// limit, as far as that one.
pub(crate) fn raise_descriptors() {
    STARTED_WITH.get_or_init(|| {
        let (soft, hard) = getrlimit(Resource::RLIMIT_NOFILE).ok()?;
        if soft >= DESCRIPTORS {
            return None;
        }
        let raised = setrlimit(Resource::RLIMIT_NOFILE, DESCRIPTORS, hard.max(DESCRIPTORS))
            .or_else(|_| setrlimit(Resource::RLIMIT_NOFILE, hard, hard));
        raised.ok().map(|()| (soft, hard))
    });
}

/// Start `command` with the limits the agent was started with.
pub(crate) fn give_back(command: &mut Command) {
    let Some(Some((soft, hard))) = STARTED_WITH.get().copied() else {
        return;
    };
    #[expect(
        unsafe_code,
        reason = "a limit of the child alone is set between fork and exec"
    )]
    // SAFETY: `setrlimit` is async-signal-safe and the closure allocates nothing.
    unsafe {
        command.pre_exec(move || {
            setrlimit(Resource::RLIMIT_NOFILE, soft, hard)?;
            Ok(())
        });
    }
}
