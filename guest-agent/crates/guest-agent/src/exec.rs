//! Commands the agent runs for the daemon: start once per exec ID, keep the output for resumable
//! reads, report how the command ended.

use std::collections::hash_map::Entry;
use std::collections::{HashMap, VecDeque};
use std::io;
use std::os::fd::{AsFd, BorrowedFd};
use std::os::unix::process::ExitStatusExt;
use std::path::Path;
use std::process::{ExitStatus, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::{Duration, SystemTime};

use nix::errno::Errno;
use nix::fcntl::{FcntlArg, fcntl};
use nix::sys::signal::{Signal, kill, killpg};
use nix::sys::wait::{WaitPidFlag, waitpid};
use nix::unistd::Pid;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::process::ChildStdin;
use tokio::process::Command;
use tokio::sync::watch;

use crate::boot::ENTRYPOINT;
use crate::error::Error;
use crate::group::{self, Group};
use crate::limits;
use crate::plugins::SERVICE_PREFIX;
use crate::reap::zombie_children;
use crate::system::Sandbox;
use crate::terminal::{self, Terminal};
use crate::user::{Identity, UserSpec, Users};
use crate::v1alpha1::{
    ExecRecord, ExecRequest, ExecStatus, OutputChunk, OutputStream, TerminalSize,
    WriteExecInputResponse,
};

/// How long the output pipes may stay open after the command exited. A background process the
/// command left behind can hold them for good, and the record must not wait on it.
const DRAIN_GRACE: Duration = Duration::from_secs(1);

const READ_SIZE: usize = 64 * 1024;

/// The most a held command's follower copies of its output at once, so a slow reader does not cost
/// the guest the retention twice.
const FOLLOW_BATCH: u64 = 1024 * 1024;

/// The most read of a stream that is not a pipe once its command has ended and its time is over: a
/// terminal's buffer is below it.
const LAST_READ: usize = 1024 * 1024;

/// How often a held command that waits looks whether a read was opened, and how many looks without
/// one release it. The looks add up to 4 hours, the longest a kubelet keeps an idle exec session,
/// and are counted, so the time a VM slept does not count.
const LOOK: Duration = Duration::from_secs(60);
const LOOKS: u32 = 4 * 60;

/// How long one write of input waits for the command to read its pipe. A write that the pipe did
/// not take whole in that time answers with what it took, and the client retries the rest, so no
/// call holds the channel for a command that reads nothing.
const INPUT_WAIT: Duration = Duration::from_secs(5);

/// The reason a record gives when the agent ends first.
const CUT_SHORT_REASON: &str = "the Guest Agent ended while the command was running";

/// Every command the agent has been asked to run in one root, by exec ID: the guest's own, or a
/// container's.
pub(crate) struct Execs {
    table: Mutex<HashMap<String, Arc<Exec>>>,
    /// How many of the newest bytes of each command's output are kept.
    retention: u64,
    /// The accounts a command's user is looked up in, and how a command takes one on.
    users: Arc<dyn Users>,
    /// The container the commands run in; `None` for the guest's own root.
    sandbox: Option<Arc<dyn Sandbox>>,
}

/// One command: its record and the output it has produced so far.
struct Exec {
    state: Mutex<State>,
    /// Signalled after every change to `state`.
    changed: watch::Sender<()>,
    /// The command's standard input, which writers take one at a time.
    input: tokio::sync::Mutex<Input>,
    /// The pseudo-terminal of a command that runs on one, from its start until its record is
    /// final, when the agent lets the terminal go.
    terminal: Mutex<Option<Arc<Terminal>>>,
    /// Whether the command was started with a process group of its own
    /// (`ExecRequest.process_group`).
    grouped: bool,
}

/// The most commands that run at once, with an input or without. The Machine's entrypoint and the
/// plugins' services are not among them and start however many run: only the commands an exec
/// started count. The services have a limit of their own, that of the list which names them.
pub(crate) const MAX_RUNNING: usize = 16;

/// The most commands with a process group of their own that run at once. They are counted apart
/// from `MAX_RUNNING`, so however many run, the other commands, a probe's among them, have their
/// places.
const MAX_RUNNING_GROUPS: usize = 192;

/// What is kept of the output of a command with a process group of its own, where the agent keeps
/// more for others: there are many of them, and they share the guest's memory.
const GROUP_RETENTION: u64 = 256 * 1024;

/// How many ended commands with a process group of their own keep their output.
const KEPT_ENDED_GROUPS: usize = 128;

/// The order commands ended in.
static ENDED: AtomicU64 = AtomicU64::new(0);

/// The standard input of a command started with one.
#[derive(Default)]
struct Input {
    /// Where the input goes, until it is closed; none for a command started without an input.
    pipe: Option<Writer>,
    /// Whether the command was started with an input at all.
    opened: bool,
    /// How many bytes of the input the pipe has taken.
    accepted: u64,
}

/// Where a command's input is written.
enum Writer {
    /// Its standard input, a pipe.
    Pipe(ChildStdin),
    /// Its pseudo-terminal, which its output is also read from.
    Terminal(Arc<Terminal>),
}

impl Writer {
    async fn write(&mut self, data: &[u8]) -> io::Result<usize> {
        match self {
            Self::Pipe(pipe) => pipe.write(data).await,
            Self::Terminal(terminal) => terminal.write(data).await,
        }
    }
}

struct State {
    record: ExecRecord,
    /// The running command's process ID, until the command has been reaped. Cleared the moment
    /// `wait` returns, so no signal reaches a process ID the kernel may have reused.
    pid: Option<u32>,
    /// How the command ended, between its being reaped and the record being final.
    ended: Option<Ended>,
    /// The command waits while the output nobody has taken fills the retention
    /// (`ExecRequest.hold_output`).
    held: bool,
    /// Where the newest read by offset began: its client has taken everything before it.
    taken: u64,
    /// How many reads by offset were opened.
    reads: u64,
    /// The newest output, from `record.earliest_offset` to `len`.
    chunks: VecDeque<OutputChunk>,
    /// The length of the output sequence: stdout and stderr in the order they were read.
    len: u64,
    /// The agent ended the command at its time limit.
    timed_out: bool,
    /// The process group of a command started with one of its own, while a process may be in it.
    group: Option<Group>,
    /// Where the command comes in the order of the ends, once its record is final.
    ended_at: u64,
}

impl State {
    /// Forget the group once no process is in it: its ID may then be another's.
    fn check_group(&mut self) {
        if self.pid.is_none()
            && let Some(group) = &self.group
            && group.signal(None) == Err(Errno::ESRCH)
        {
            self.group = None;
        }
    }

    /// End every process of the group, if one may be left.
    fn kill_group(&self) {
        if let Some(group) = &self.group {
            // It may be empty already.
            let _ = group.signal(Some(Signal::SIGKILL));
        }
    }
}

enum Ended {
    /// The status, and the guest's clock when the command was reaped.
    Exit(ExitStatus, SystemTime),
    Lost(String),
}

/// What a read of the output found.
pub(crate) struct Output {
    pub(crate) chunks: Vec<OutputChunk>,
    /// Set once the command has ended and `chunks` ends the output.
    pub(crate) record: Option<ExecRecord>,
}

/// Follows one command's output.
pub(crate) struct Follower {
    exec: Arc<Exec>,
    changed: watch::Receiver<()>,
    after: u64,
    /// Where the stream of a held command's read ends, for the client to say what it has taken by
    /// reading again; `None` follows to the record.
    end: Option<u64>,
    /// Set once the final record has been delivered.
    done: bool,
}

/// Whether a command counts towards `MAX_RUNNING` and is held to it: the entrypoint and the
/// plugins' services are not, since the client starts neither.
fn counted(exec_id: &str) -> bool {
    exec_id != ENTRYPOINT && !exec_id.starts_with(SERVICE_PREFIX)
}

fn as_pid(pid: u32) -> Result<Pid, Error> {
    i32::try_from(pid)
        .map(Pid::from_raw)
        .map_err(|_| Error::Invalid(format!("process ID {pid} does not fit a signal target")))
}

/// Signal a command's process group, and the command itself where it runs and left the group.
fn signal_group(group: &Group, command: Option<Pid>, signal: Signal) -> Result<(), Errno> {
    let sent = group.signal(Some(signal));
    match command {
        Some(command) if !group.holds(command) => kill(command, signal),
        _ => sent,
    }
}

/// Let go of the groups that have emptied since their commands ended, and of the descriptor each
/// holds.
fn close_empty_groups(table: &HashMap<String, Arc<Exec>>) {
    for exec in table.values().filter(|exec| exec.grouped) {
        lock(&exec.state).check_group();
    }
}

/// Drop the output of the oldest of the ended commands with a process group of their own, beyond
/// those that keep it.
fn drop_ended_output(table: &HashMap<String, Arc<Exec>>) {
    let mut ended: Vec<(u64, &Arc<Exec>)> = table
        .values()
        .filter(|exec| exec.grouped)
        .filter_map(|exec| {
            let at = lock(&exec.state).ended_at;
            (at != 0).then_some((at, exec))
        })
        .collect();
    let Some(excess) = ended.len().checked_sub(KEPT_ENDED_GROUPS) else {
        return;
    };
    ended.sort_unstable_by_key(|(at, _)| *at);
    for (_, exec) in &ended[..excess] {
        let mut state = lock(&exec.state);
        state.chunks = VecDeque::new();
        state.record.earliest_offset = state.len;
    }
}

pub(crate) fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    // A poisoned lock means a task panicked inside a state update; the program ends then.
    mutex
        .lock()
        .unwrap_or_else(|_| unreachable!("a task panicked while holding an exec lock"))
}

impl Execs {
    pub(crate) fn new(retention: u64, users: Arc<dyn Users>) -> Self {
        Self {
            table: Mutex::default(),
            retention,
            users,
            sandbox: None,
        }
    }

    /// The commands of the container `sandbox`, kept and run as these are, whose exec ID
    /// `entrypoint` is the container's process.
    pub(crate) fn within(&self, sandbox: Arc<dyn Sandbox>) -> Self {
        Self {
            table: Mutex::default(),
            retention: self.retention,
            users: self.users.clone(),
            sandbox: Some(sandbox),
        }
    }

    /// The record of an exec, or `None` when there is none under the ID.
    pub(crate) fn record(&self, exec_id: &str) -> Option<ExecRecord> {
        self.find(exec_id)
            .ok()
            .map(|exec| lock(&exec.state).record.clone())
    }

    /// The identity `spec` names in the accounts of the root the commands run in: the agent's own
    /// now, or the container's. A name that is not there is an `io::ErrorKind::NotFound` error.
    pub(crate) fn identity(&self, spec: &UserSpec) -> io::Result<Identity> {
        let accounts = match &self.sandbox {
            Some(sandbox) => self.users.accounts_in(sandbox.root())?,
            None => self.users.accounts()?,
        };
        spec.resolve(&accounts)
    }

    /// Spawn a command `command` built, in the container's PID namespace when the commands run in
    /// one.
    pub(crate) fn spawn(&self, command: &mut Command) -> io::Result<tokio::process::Child> {
        match &self.sandbox {
            Some(sandbox) => sandbox.spawn(command, false),
            None => command.spawn(),
        }
    }

    /// A command for `program` with exactly `env`, in `working_dir` when that is not empty. With
    /// an `identity` it runs as it and gets its `HOME` unless `env` sets one; with none it runs
    /// as the agent does. The caller sets the standard streams.
    pub(crate) fn command(
        &self,
        program: &str,
        args: &[String],
        env: &HashMap<String, String>,
        working_dir: &str,
        identity: Option<&Identity>,
    ) -> Command {
        self.build(program, args, env, working_dir, identity, false)
    }

    /// `command`, for the container's own process when `process` is set.
    fn build(
        &self,
        program: &str,
        args: &[String],
        env: &HashMap<String, String>,
        working_dir: &str,
        identity: Option<&Identity>,
        process: bool,
    ) -> Command {
        let mut command = Command::new(program);
        command.args(args).env_clear().envs(env);
        limits::give_back(command.as_std_mut());
        // The container's working directory is entered within its root, after the namespace.
        match &self.sandbox {
            Some(sandbox) => sandbox.enter(command.as_std_mut(), working_dir, process),
            None if !working_dir.is_empty() => {
                command.current_dir(working_dir);
            }
            None => {}
        }
        if let Some(identity) = identity {
            if let (Some(home), false) = (&identity.home, env.contains_key("HOME")) {
                command.env("HOME", home);
            }
            self.users.run_as(command.as_std_mut(), identity);
        }
        command
    }

    /// Start the command under its exec ID, or return the record of the earlier start. With an
    /// `identity` the command runs as it and gets its `HOME` unless the request sets one; with
    /// none it runs as the agent does.
    pub(crate) fn start(
        &self,
        request: ExecRequest,
        identity: Option<&Identity>,
    ) -> Result<ExecRecord, Error> {
        if request.exec_id.is_empty() {
            return Err(Error::Invalid("exec_id is empty".into()));
        }
        let Some((program, args)) = request.argv.split_first() else {
            return Err(Error::Invalid("argv is empty".into()));
        };
        let window = request
            .terminal
            .as_ref()
            .map(terminal::window)
            .transpose()?;

        if request.process_group && !group::supported() {
            return Err(Error::PreconditionFailed(
                "the guest's kernel cannot signal a process group by handle".into(),
            ));
        }

        // The table stays locked across the spawn, so two starts of one ID cannot both run.
        let mut table = lock(&self.table);
        if counted(&request.exec_id) && !table.contains_key(&request.exec_id) {
            let running = table
                .iter()
                .filter(|(id, exec)| {
                    counted(id)
                        && exec.grouped == request.process_group
                        && lock(&exec.state).pid.is_some()
                })
                .count();
            let most = if request.process_group {
                close_empty_groups(&table);
                drop_ended_output(&table);
                MAX_RUNNING_GROUPS
            } else {
                MAX_RUNNING
            };
            if running >= most {
                return Err(Error::Exhausted(format!(
                    "{running} commands are running; the most is {most}"
                )));
            }
        }
        let exec = match table.entry(request.exec_id.clone()) {
            Entry::Occupied(known) => return Ok(lock(&known.get().state).record.clone()),
            Entry::Vacant(slot) => slot
                .insert(Arc::new(Exec::new(
                    &request.exec_id,
                    request.hold_output,
                    request.process_group,
                )))
                .clone(),
        };

        let process = self.sandbox.is_some() && request.exec_id == ENTRYPOINT;
        let mut command = self.build(
            program,
            args,
            &request.env,
            &request.working_dir,
            identity,
            process,
        );
        let opened = match &window {
            Some(window) => Terminal::open(window, identity.map(|identity| identity.uid)).and_then(
                |(terminal, secondary)| {
                    terminal::attach(&mut command, &secondary)?;
                    Ok(Some(Arc::new(terminal)))
                },
            ),
            None => {
                command
                    .stdin(if request.stdin {
                        Stdio::piped()
                    } else {
                        Stdio::null()
                    })
                    .stdout(Stdio::piped())
                    .stderr(Stdio::piped());
                // A command on a terminal leads a session, and so a group, of its own.
                if request.process_group {
                    command.process_group(0);
                }
                Ok(None)
            }
        };
        // The command holds the terminal's secondary side until it is dropped after the spawn, so
        // the terminal's output ends when the command and what it started have closed it.
        let spawn = |command: &mut Command| match &self.sandbox {
            Some(sandbox) => sandbox.spawn(command, process),
            None => command.spawn(),
        };
        match opened.and_then(|terminal| Ok((spawn(&mut command)?, terminal))) {
            Ok((mut child, terminal)) => {
                let sources = match &terminal {
                    Some(terminal) => {
                        vec![(OutputStream::Stdout, Source::Terminal(terminal.clone()))]
                    }
                    None => {
                        let stdout = child.stdout.take().map(Source::Stdout);
                        let stderr = child.stderr.take().map(Source::Stderr);
                        stdout
                            .map(|source| (OutputStream::Stdout, source))
                            .into_iter()
                            .chain(stderr.map(|source| (OutputStream::Stderr, source)))
                            .collect()
                    }
                };
                let writer = match terminal {
                    Some(terminal) => {
                        *lock(&exec.terminal) = Some(terminal.clone());
                        Some(Writer::Terminal(terminal))
                    }
                    None => child.stdin.take().map(Writer::Pipe),
                };
                if let Some(pipe) = writer {
                    // Nobody else holds the exec yet, so the lock is free; a writer that took it
                    // first would find no pipe and refuse as an exec with no input.
                    if let Ok(mut input) = exec.input.try_lock() {
                        *input = Input {
                            pipe: Some(pipe),
                            opened: true,
                            accepted: 0,
                        };
                    }
                }
                let timeout = (request.timeout_seconds != 0)
                    .then(|| Duration::from_secs(u64::from(request.timeout_seconds)));
                let record = {
                    let mut state = lock(&exec.state);
                    state.record.status = ExecStatus::Started.into();
                    state.pid = child.id();
                    if let (true, Some(pid)) = (exec.grouped, state.pid) {
                        match as_pid(pid).and_then(|pid| {
                            Group::of(pid).map_err(|errno| Error::Io {
                                context: "hold the command's process group".into(),
                                source: errno.into(),
                            })
                        }) {
                            Ok(group) => state.group = Some(group),
                            // A group that cannot be held could not be ended later, so the
                            // command ends now, while its ID is still its own.
                            Err(error) => {
                                if let Ok(pid) = as_pid(pid) {
                                    let _ = killpg(pid, Signal::SIGKILL);
                                    let _ = kill(pid, Signal::SIGKILL);
                                }
                                state.record.status = ExecStatus::CutShort.into();
                                state.record.reason = error.to_string();
                            }
                        }
                    }
                    state.record.clone()
                };
                let retention = exec.retention(self.retention);
                tokio::spawn(supervise(exec, retention, timeout, child, sources));
                Ok(record)
            }
            Err(error) => {
                let mut state = lock(&exec.state);
                state.record.status = ExecStatus::NotStarted.into();
                state.record.reason = format!("cannot start {program}: {error}");
                Ok(state.record.clone())
            }
        }
    }

    /// Follow an exec's output from after the offset, or from `tail` bytes before the end of what
    /// is held now when `tail` is non-zero. Both at once is invalid. A read by offset of a held
    /// command takes what is before the offset.
    pub(crate) fn follow(&self, exec_id: &str, after: u64, tail: u64) -> Result<Follower, Error> {
        let exec = self.find(exec_id)?;
        if tail != 0 && after != 0 {
            return Err(Error::Invalid(
                "tail_bytes and after_offset are both set".to_owned(),
            ));
        }
        let (after, end) = {
            let mut state = lock(&exec.state);
            if tail != 0 {
                let after = state
                    .len
                    .saturating_sub(tail)
                    .max(state.record.earliest_offset);
                (after, None)
            } else {
                if after > state.len {
                    return Err(Error::Invalid(format!(
                        "after_offset {after} is beyond the {} bytes of output",
                        state.len
                    )));
                }
                check_held(&state, after)?;
                state.taken = state.taken.max(after);
                state.reads += 1;
                let window = (exec.retention(self.retention) / 2).max(1);
                (after, state.held.then(|| after + window))
            }
        };
        exec.changed.send_replace(());
        let changed = exec.changed.subscribe();
        Ok(Follower {
            exec,
            changed,
            after,
            end,
            done: false,
        })
    }

    /// Whether the exec's command runs.
    pub(crate) fn running(&self, exec_id: &str) -> bool {
        self.record(exec_id)
            .is_some_and(|record| record.status() == ExecStatus::Started)
    }

    /// Let go of the record of an exec that ended, and of its output.
    pub(crate) fn forget(&self, exec_id: &str) {
        lock(&self.table).remove(exec_id);
    }

    /// The final record of an exec, once the command has ended or failed to start.
    pub(crate) async fn wait(&self, exec_id: &str) -> Result<ExecRecord, Error> {
        let exec = self.find(exec_id)?;
        let mut changed = exec.changed.subscribe();
        loop {
            {
                let state = lock(&exec.state);
                if state.record.status() != ExecStatus::Started {
                    return Ok(state.record.clone());
                }
            }
            changed.changed().await.map_err(|_| Error::Io {
                context: format!("wait for exec {exec_id}"),
                source: std::io::Error::other("the exec was dropped"),
            })?;
        }
    }

    /// Deliver a signal to a running command.
    pub(crate) fn signal(&self, exec_id: &str, signal: i32) -> Result<(), Error> {
        let signal = Signal::try_from(signal)
            .map_err(|_| Error::Invalid(format!("{signal} is not a signal number")))?;
        let exec = self.find(exec_id)?;
        // The lock is held while signalling: the command's end is recorded under it, so a
        // process ID is only signalled while the record still says it is running.
        let mut state = lock(&exec.state);
        let pid = state.pid.map(as_pid).transpose()?;
        let sent = match (&state.group, pid) {
            (Some(group), pid) => signal_group(group, pid, signal),
            (None, Some(pid)) => kill(pid, signal),
            (None, None) => Err(Errno::ESRCH),
        };
        match sent {
            Ok(()) => Ok(()),
            // Nothing is left of the command, or of its group.
            Err(Errno::ESRCH) if pid.is_none() => {
                state.group = None;
                Err(Error::PreconditionFailed(format!(
                    "exec {exec_id} is not running"
                )))
            }
            Err(errno) => Err(Error::Io {
                context: format!("signal exec {exec_id}"),
                source: errno.into(),
            }),
        }
    }

    /// Set the window size of a running command's terminal.
    pub(crate) fn resize(&self, exec_id: &str, size: &TerminalSize) -> Result<(), Error> {
        let window = terminal::window(size)?;
        let exec = self.find(exec_id)?;
        if lock(&exec.state).pid.is_none() {
            return Err(Error::PreconditionFailed(format!(
                "exec {exec_id} is not running"
            )));
        }
        let Some(terminal) = lock(&exec.terminal).clone() else {
            return Err(Error::PreconditionFailed(format!(
                "exec {exec_id} was started with no terminal"
            )));
        };
        terminal.resize(&window).map_err(|source| Error::Io {
            context: format!("resize the terminal of exec {exec_id}"),
            source,
        })
    }

    /// Write to a running command's input at `offset` of the input as one sequence, and close it
    /// when `close` is set. The bytes before what the pipe has taken are skipped, so a repeat
    /// writes nothing twice. A command that does not read within [`INPUT_WAIT`] leaves the rest
    /// untaken, which the answer's offset tells.
    pub(crate) async fn write_input(
        &self,
        exec_id: &str,
        offset: u64,
        data: &[u8],
        close: bool,
    ) -> Result<WriteExecInputResponse, Error> {
        let exec = self.find(exec_id)?;
        let mut input = exec.input.lock().await;
        if !input.opened {
            return Err(Error::PreconditionFailed(format!(
                "exec {exec_id} was started with no input"
            )));
        }
        if offset > input.accepted {
            return Err(Error::Invalid(format!(
                "offset {offset} is beyond the {} bytes of input taken",
                input.accepted
            )));
        }
        let skip = usize::try_from(input.accepted - offset).unwrap_or(usize::MAX);
        let fresh = data.get(skip..).unwrap_or_default();
        if input.pipe.is_none() {
            if !fresh.is_empty() {
                return Err(Error::PreconditionFailed(format!(
                    "the input of exec {exec_id} is closed"
                )));
            }
            return Ok(WriteExecInputResponse {
                accepted_offset: input.accepted,
                closed: true,
            });
        }
        if lock(&exec.state).pid.is_none() {
            return Err(Error::PreconditionFailed(format!(
                "exec {exec_id} is not running"
            )));
        }
        let deadline = tokio::time::Instant::now() + INPUT_WAIT;
        let mut taken = 0;
        while taken < fresh.len() {
            let Some(pipe) = input.pipe.as_mut() else {
                break;
            };
            match tokio::time::timeout_at(deadline, pipe.write(&fresh[taken..])).await {
                Ok(Ok(n)) => {
                    taken += n;
                    input.accepted += n as u64;
                }
                // The command ended or closed its end: nothing more is taken, and the record says
                // how it ended.
                Ok(Err(error)) if error.kind() == io::ErrorKind::BrokenPipe => {
                    input.pipe = None;
                    return Err(Error::PreconditionFailed(format!(
                        "exec {exec_id} reads no more input"
                    )));
                }
                Ok(Err(error)) => {
                    return Err(Error::Io {
                        context: format!("write the input of exec {exec_id}"),
                        source: error,
                    });
                }
                Err(_) => break,
            }
        }
        if close && taken == fresh.len() {
            input.pipe = None;
        }
        Ok(WriteExecInputResponse {
            accepted_offset: input.accepted,
            closed: input.pipe.is_none(),
        })
    }

    /// End every running command and record that the agent ended before it did.
    pub(crate) fn cut_short(&self) {
        let execs: Vec<Arc<Exec>> = lock(&self.table).values().cloned().collect();
        for exec in execs {
            let mut state = lock(&exec.state);
            let group = state.group.take();
            let pid = state.pid.take();
            if let Some(group) = &group {
                // The group may be empty already.
                let _ = signal_group(group, pid.and_then(|pid| as_pid(pid).ok()), Signal::SIGKILL);
            }
            if let Some(pid) = pid {
                if let (None, Ok(pid)) = (&group, as_pid(pid)) {
                    // The command may have ended already; the record decides what is reported.
                    let _ = kill(pid, Signal::SIGKILL);
                }
                state.record.status = ExecStatus::CutShort.into();
                state.record.reason = CUT_SHORT_REASON.into();
                drop(state);
                exec.changed.send_replace(());
            }
        }
    }

    fn find(&self, exec_id: &str) -> Result<Arc<Exec>, Error> {
        lock(&self.table)
            .get(exec_id)
            .cloned()
            .ok_or_else(|| Error::NotFound(format!("exec {exec_id}")))
    }
}

impl Exec {
    fn new(exec_id: &str, held: bool, grouped: bool) -> Self {
        Self {
            state: Mutex::new(State {
                record: ExecRecord {
                    exec_id: exec_id.to_owned(),
                    ..ExecRecord::default()
                },
                pid: None,
                ended: None,
                held,
                taken: 0,
                reads: 0,
                chunks: VecDeque::new(),
                len: 0,
                timed_out: false,
                group: None,
                ended_at: 0,
            }),
            changed: watch::Sender::new(()),
            input: tokio::sync::Mutex::default(),
            terminal: Mutex::default(),
            grouped,
        }
    }

    /// What is kept of this command's output, of the `most` kept of any.
    fn retention(&self, most: u64) -> u64 {
        if self.grouped {
            most.min(GROUP_RETENTION)
        } else {
            most
        }
    }

    /// How many bytes may be read of a command's stream now, waiting while a held command's output
    /// not taken fills `retention`. A command whose wait nobody reads through is held no longer.
    async fn room(&self, retention: u64) -> usize {
        let mut changed = self.changed.subscribe();
        let mut waited = (0, None);
        loop {
            changed.borrow_and_update();
            {
                let mut state = lock(&self.state);
                let room = retention.saturating_sub(state.len - state.taken);
                if !state.held || room > 0 {
                    let room = if state.held { room } else { u64::MAX };
                    return usize::try_from(room).map_or(READ_SIZE, |room| room.min(READ_SIZE));
                }
                if waited.1.replace(state.reads) != Some(state.reads) {
                    waited.0 = 0;
                }
                if waited.0 >= LOOKS {
                    state.held = false;
                    continue;
                }
            }
            // The sender lives as long as the exec, so the wait ends by a change or by the look.
            if tokio::time::timeout(LOOK, changed.changed()).await.is_err() {
                waited.0 += 1;
            }
        }
    }

    /// Add output, dropping the oldest bytes beyond `retention`, of a held command only those that
    /// were taken.
    fn append(&self, retention: u64, stream: OutputStream, data: &[u8]) {
        let mut state = lock(&self.state);
        let offset = state.len;
        state.len += data.len() as u64;
        match state.chunks.back_mut() {
            // Small writes share a chunk, so what a chunk costs besides its bytes stays small.
            Some(last)
                if last.stream == i32::from(stream)
                    && last.data.len() + data.len() <= READ_SIZE =>
            {
                last.data.extend_from_slice(data);
            }
            _ => state.chunks.push_back(OutputChunk {
                stream: stream.into(),
                offset,
                data: data.to_vec(),
            }),
        }
        let mut excess = (state.len - state.record.earliest_offset).saturating_sub(retention);
        if state.held {
            excess = excess.min(state.taken.saturating_sub(state.record.earliest_offset));
        }
        while excess > 0 {
            let Some(front) = state.chunks.front_mut() else {
                break;
            };
            let held = front.data.len() as u64;
            if held <= excess {
                state.chunks.pop_front();
                state.record.earliest_offset += held;
                excess -= held;
            } else {
                // `excess` is below the chunk's length, which fits memory.
                front
                    .data
                    .drain(..usize::try_from(excess).unwrap_or(usize::MAX));
                front.offset += excess;
                state.record.earliest_offset += excess;
                excess = 0;
            }
        }
        drop(state);
        self.changed.send_replace(());
    }

    /// The command has been reaped: note how, and take its process ID out of reach of a signal.
    fn reaped(&self, ended: Ended) {
        let mut state = lock(&self.state);
        if state.pid.take().is_some() {
            state.ended = Some(ended);
        }
        state.check_group();
    }

    /// The output is drained: the record becomes final, unless the agent ending already did that.
    fn finish(&self) {
        let mut state = lock(&self.state);
        if state.record.status() == ExecStatus::Started {
            state.ended_at = ENDED.fetch_add(1, Ordering::Relaxed) + 1;
            match state.ended.take() {
                Some(Ended::Exit(status, at)) => {
                    state.record.status = ExecStatus::Exited.into();
                    state.record.ended_at = Some(at.into());
                    state.record.exit_code = status.code().unwrap_or_default();
                    state.record.term_signal = status.signal().unwrap_or_default();
                    state.record.timed_out = state.timed_out && state.record.term_signal == 9;
                }
                Some(Ended::Lost(reason)) => {
                    state.record.status = ExecStatus::CutShort.into();
                    state.record.reason = reason;
                }
                None => {}
            }
        }
        drop(state);
        self.changed.send_replace(());
    }
}

/// The identity `spec` names in the root `execs` run in, resolved off the async threads. A name
/// that is not there is not found.
pub(crate) async fn resolve(execs: Arc<Execs>, spec: UserSpec) -> Result<Identity, Error> {
    let resolved = tokio::task::spawn_blocking(move || execs.identity(&spec))
        .await
        .map_err(|joined| Error::Io {
            context: "resolve the user".into(),
            source: io::Error::other(joined),
        })?;
    resolved.map_err(|error| match error.kind() {
        io::ErrorKind::NotFound => Error::NotFound(error.to_string()),
        _ => Error::Io {
            context: "resolve the user".into(),
            source: error,
        },
    })
}

/// Wait for every exited child of `parent` that no exec of `tables` owns: a process the agent
/// never started, which was handed to it when its own parent exited.
pub(crate) fn reap_orphans(tables: &[Arc<Execs>], parent: Pid) {
    // The tables stay locked while the children are waited for. `start` holds its table from
    // before a spawn until the new process ID is recorded, so no child of an exec looks like an
    // orphan.
    let held: Vec<_> = tables.iter().map(|execs| lock(&execs.table)).collect();
    let owned: Vec<u32> = held
        .iter()
        .flat_map(|table| table.values())
        .filter_map(|exec| lock(&exec.state).pid)
        .collect();
    for pid in zombie_children(Path::new("/proc"), parent) {
        if !u32::try_from(pid.as_raw()).is_ok_and(|raw| owned.contains(&raw)) {
            // The orphan's status goes to no one.
            let _ = waitpid(pid, Some(WaitPidFlag::WNOHANG));
        }
    }
}

/// Fail a read that starts before the earliest offset still held, naming that offset.
fn check_held(state: &State, after: u64) -> Result<(), Error> {
    let earliest = state.record.earliest_offset;
    if after < earliest {
        return Err(Error::OutOfRange {
            earliest_offset: earliest,
        });
    }
    Ok(())
}

impl Follower {
    /// The output not yet delivered, waiting while there is none and the command still runs, and
    /// `None` after the record or at the end of a held command's read.
    ///
    /// Fails when the retention has dropped output the follower has not yet been given.
    pub(crate) async fn next(&mut self) -> Result<Option<Output>, Error> {
        while !self.done {
            // Mark the signals so far as seen before reading, so none that follows is missed.
            self.changed.borrow_and_update();
            let output = {
                let state = lock(&self.exec.state);
                check_held(&state, self.after)?;
                let upto = match self.end {
                    Some(end) => state.len.min(end).min(self.after + FOLLOW_BATCH),
                    None => state.len,
                };
                let finished = state.record.status() != ExecStatus::Started && upto == state.len;
                let chunks = chunks_between(&state.chunks, self.after, upto);
                self.after = upto;
                Output {
                    chunks,
                    record: finished.then(|| state.record.clone()),
                }
            };
            if !output.chunks.is_empty() || output.record.is_some() {
                self.done = output.record.is_some();
                return Ok(Some(output));
            }
            if self.end.is_some_and(|end| self.after >= end) {
                return Ok(None);
            }
            if self.changed.changed().await.is_err() {
                return Ok(None);
            }
        }
        Ok(None)
    }
}

/// The part of the output sequence after `after` and up to `upto`, cutting the chunks that straddle
/// them.
fn chunks_between(chunks: &VecDeque<OutputChunk>, after: u64, upto: u64) -> Vec<OutputChunk> {
    chunks
        .iter()
        .skip_while(|chunk| chunk.offset + chunk.data.len() as u64 <= after)
        .take_while(|chunk| chunk.offset.max(after) < upto)
        .map(|chunk| {
            // Both are within the chunk, whose length fits memory.
            let within = |at: u64| {
                usize::try_from(at.saturating_sub(chunk.offset))
                    .map_or(chunk.data.len(), |at| at.min(chunk.data.len()))
            };
            let skip = within(after);
            OutputChunk {
                stream: chunk.stream,
                offset: chunk.offset + skip as u64,
                data: chunk.data[skip..within(upto)].to_vec(),
            }
        })
        .collect()
}

/// Where a command's output is read from.
enum Source {
    Stdout(tokio::process::ChildStdout),
    Stderr(tokio::process::ChildStderr),
    /// The command's terminal, whose output is read as stdout.
    Terminal(Arc<Terminal>),
}

impl Source {
    async fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        match self {
            Self::Stdout(pipe) => pipe.read(buf).await,
            Self::Stderr(pipe) => pipe.read(buf).await,
            Self::Terminal(terminal) => terminal.read(buf).await,
        }
    }

    /// The most the kernel holds of the stream.
    fn capacity(&self) -> usize {
        fcntl(self.as_fd(), FcntlArg::F_GETPIPE_SZ)
            .ok()
            .and_then(|size| usize::try_from(size).ok())
            .unwrap_or(LAST_READ)
    }
}

impl AsFd for Source {
    fn as_fd(&self) -> BorrowedFd<'_> {
        match self {
            Self::Stdout(pipe) => pipe.as_fd(),
            Self::Stderr(pipe) => pipe.as_fd(),
            Self::Terminal(terminal) => terminal.as_fd(),
        }
    }
}

/// Own the child until it ends: collect its output, then record how it ended.
async fn supervise(
    exec: Arc<Exec>,
    retention: u64,
    timeout: Option<Duration>,
    mut child: tokio::process::Child,
    sources: Vec<(OutputStream, Source)>,
) {
    let mut pumps = tokio::task::JoinSet::new();
    let over = watch::Sender::new(false);
    for (stream, source) in sources {
        pumps.spawn(pump(
            exec.clone(),
            retention,
            stream,
            source,
            over.subscribe(),
        ));
    }
    // The process ID is out of reach of a signal from here on, whatever the pipes still hold.
    let deadline = timeout.map(|limit| tokio::time::Instant::now() + limit);
    let waited = match deadline {
        Some(deadline) => match tokio::time::timeout_at(deadline, child.wait()).await {
            Ok(waited) => waited,
            Err(_) => {
                // The limit passed with the command still running: end it, and say so in the
                // record. A command that ended on its own at the same moment is not marked.
                {
                    let mut state = lock(&exec.state);
                    state.timed_out = true;
                    state.kill_group();
                }
                // The command may have ended already; the record decides what is reported.
                let _ = child.start_kill();
                child.wait().await
            }
        },
        None => child.wait().await,
    };
    exec.reaped(match waited {
        Ok(status) => Ended::Exit(status, SystemTime::now()),
        Err(error) => Ended::Lost(format!("the agent lost the command: {error}")),
    });
    let drained = tokio::time::timeout(DRAIN_GRACE, async {
        while pumps.join_next().await.is_some() {}
    })
    .await;
    if drained.is_err() {
        over.send_replace(true);
        while pumps.join_next().await.is_some() {}
    }
    exec.finish();
    // A terminal is closed once its command has ended, so the agent holds no descriptor for a
    // record that is final; its input then answers as closed.
    if lock(&exec.terminal).take().is_some() {
        exec.input.lock().await.pipe = None;
    }
    // The time limit holds for what the command left in its group too.
    if let Some(deadline) = deadline
        && lock(&exec.state).group.is_some()
    {
        tokio::time::sleep_until(deadline).await;
        lock(&exec.state).kill_group();
    }
}

/// Read a command's stream to its end, or until `over` says the time for it has passed. What the
/// kernel then holds of it is read whatever the retention, since the command may have written it
/// before it ended.
async fn pump(
    exec: Arc<Exec>,
    retention: u64,
    stream: OutputStream,
    mut source: Source,
    mut over: watch::Receiver<bool>,
) {
    let mut buf = vec![0; READ_SIZE];
    // A read error ends the stream like end of file; the command's own end is still recorded.
    loop {
        let read = async {
            let room = exec.room(retention).await;
            source.read(&mut buf[..room]).await
        };
        let n = tokio::select! {
            read = read => match read {
                Ok(n) if n > 0 => n,
                _ => return,
            },
            _ = over.wait_for(|over| *over) => break,
        };
        exec.append(retention, stream, &buf[..n]);
    }
    let mut left = source.capacity();
    while left > 0 {
        let most = left.min(READ_SIZE);
        let Ok(n @ 1..) = nix::unistd::read(source.as_fd(), &mut buf[..most]) else {
            return;
        };
        exec.append(retention, stream, &buf[..n]);
        left -= n;
    }
}
