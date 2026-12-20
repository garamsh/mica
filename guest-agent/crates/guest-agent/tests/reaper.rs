//! The reaper of a Pod that shares one PID namespace, run from the agent's own binary as the
//! guest runs it. It needs root, as the agent has in the guest: a caller that is not root runs the
//! test again under passwordless sudo, which the GitHub-hosted runner provides, and where that is
//! not there the test fails: it does not skip.

use std::fs::{self, File};
use std::io::{Read, Seek, SeekFrom};
use std::os::unix::fs::{MetadataExt, PermissionsExt};
use std::os::unix::process::CommandExt;
use std::path::Path;
use std::process::Command;

use nix::sys::signal::{Signal, kill};
use nix::unistd::Pid;

type Result<T = ()> = std::result::Result<T, Box<dyn std::error::Error>>;

/// Whether the caller is root and so goes on. Otherwise it runs the test `name` alone under sudo,
/// requires that to have passed, and reports that the caller is done.
fn root_or_rerun(name: &str) -> Result<bool> {
    // The owner of /proc/self is the user the process runs as.
    if fs::metadata("/proc/self")?.uid() == 0 {
        return Ok(true);
    }
    let out = Command::new("sudo")
        .arg("-n")
        .arg(std::env::current_exe()?)
        .args(["--exact", name, "--test-threads=1", "--nocapture"])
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

/// The reaper a test started, which ends with it.
struct Reaper(Pid);

impl Drop for Reaper {
    fn drop(&mut self) {
        let _ = kill(self.0, Signal::SIGKILL);
        let _ = nix::sys::wait::waitpid(self.0, None);
    }
}

/// Whether the readable memory of `pid` holds `needle`.
fn memory_holds(pid: &str, needle: &[u8]) -> Result<bool> {
    let maps = fs::read_to_string(format!("/proc/{pid}/maps"))?;
    let mut memory = File::open(format!("/proc/{pid}/mem"))?;
    for line in maps.lines() {
        let mut fields = line.split_whitespace();
        let (Some(range), Some(perms)) = (fields.next(), fields.next()) else {
            continue;
        };
        let Some((start, end)) = range.split_once('-') else {
            continue;
        };
        let (start, end) = (
            u64::from_str_radix(start, 16)?,
            u64::from_str_radix(end, 16)?,
        );
        if !perms.starts_with('r') || end - start > 1 << 30 {
            continue;
        }
        let mut region = vec![0; usize::try_from(end - start)?];
        // A region the kernel will not read, as `[vvar]`, holds nothing of the agent's.
        if memory.seek(SeekFrom::Start(start)).is_err() || memory.read_exact(&mut region).is_err() {
            continue;
        }
        if region.windows(needle.len()).any(|window| window == needle) {
            return Ok(true);
        }
    }
    Ok(false)
}

/// The reaper is the agent's binary run again under the reaper's name, so none of the memory the
/// agent had reaches it, and it keeps no privilege: `nobody`, no capability, `no_new_privs`, not
/// dumpable, in an empty root. A container process without `CAP_SYS_PTRACE`, root as a container's
/// is by default, reaches neither its root nor its memory; with `CAP_SYS_PTRACE`, which the kernel
/// lets through every such check, its root is empty and its memory holds nothing of the agent's.
#[test]
fn the_reaper_is_the_agent_run_again_with_no_privilege() -> Result {
    if !root_or_rerun("the_reaper_is_the_agent_run_again_with_no_privilege")? {
        return Ok(());
    }
    // A secret only the process that starts the reaper holds, as the agent holds its own.
    let mut bytes = [0_u8; 16];
    File::open("/dev/urandom")?.read_exact(&mut bytes)?;
    let marker: String = bytes.iter().map(|byte| format!("{byte:02x}")).collect();
    assert!(
        memory_holds("self", marker.as_bytes())?,
        "the scan does not find what is there"
    );
    let empty = tempfile::tempdir()?;
    fs::set_permissions(empty.path(), fs::Permissions::from_mode(0o555))?;

    let (reaper, _namespace) = guest_agent::start_reaper(
        Path::new(env!("CARGO_BIN_EXE_guest-agent")),
        empty.path(),
        &[],
    )?;
    let _reaper = Reaper(reaper);

    // The start returns once the reaper has reported that it gave up its privileges.
    assert_eq!(
        fs::read(format!("/proc/{reaper}/cmdline"))?,
        format!("{}\0{}\0", guest_agent::REAPER, empty.path().display()).into_bytes()
    );
    let status = fs::read_to_string(format!("/proc/{reaper}/status"))?;
    for line in [
        "Uid:\t65534\t65534\t65534\t65534",
        "Gid:\t65534\t65534\t65534\t65534",
        // No supplementary group: the kernel ends the empty list with its separator.
        "Groups:\t \n",
        "CapInh:\t0000000000000000",
        "CapPrm:\t0000000000000000",
        "CapEff:\t0000000000000000",
        "CapBnd:\t0000000000000000",
        "CapAmb:\t0000000000000000",
        "NoNewPrivs:\t1",
    ] {
        assert!(status.contains(line), "{line:?} not in {status}");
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
    assert!(
        !memory_holds(&reaper.to_string(), marker.as_bytes())?,
        "the reaper's memory holds the agent's"
    );

    let mut command = Command::new("sh");
    command.args([
        "-c",
        &format!(
            "ls /proc/{reaper}/root/ >/dev/null 2>&1 && echo root; \
             (exec 3< /proc/{reaper}/mem) 2>/dev/null && echo mem; echo done"
        ),
    ]);
    drop_ptrace(&mut command);
    let out = command.output()?;
    assert_eq!(String::from_utf8_lossy(&out.stdout), "done\n");
    Ok(())
}

/// Start `command` without `CAP_SYS_PTRACE`, as a container's root is by default.
#[expect(
    unsafe_code,
    reason = "dropping a capability runs in the forked child before it execs"
)]
fn drop_ptrace(command: &mut Command) {
    // SAFETY: the closure makes one system call and allocates nothing.
    unsafe {
        command.pre_exec(|| {
            // `CAP_SYS_PTRACE`, by its number.
            nix::libc::prctl(nix::libc::PR_CAPBSET_DROP, 19, 0, 0, 0);
            Ok(())
        });
    }
}

/// A reaper that ends before it gives up its privileges, as one that cannot move into its root
/// does, is an error of the start, not a namespace no container can start in.
#[test]
fn a_reaper_that_ends_before_it_is_ready_is_an_error() -> Result {
    if !root_or_rerun("a_reaper_that_ends_before_it_is_ready_is_an_error")? {
        return Ok(());
    }
    let missing = tempfile::tempdir()?.path().join("missing");

    let started =
        guest_agent::start_reaper(Path::new(env!("CARGO_BIN_EXE_guest-agent")), &missing, &[]);

    let error = started.err().ok_or("the reaper started without its root")?;
    assert!(error.to_string().contains("ended before"), "{error}");
    Ok(())
}
