//! The Guest Agent's service, driven through the generated client over a Unix socket in a
//! temporary directory. The server code is the production one; only the listener differs.

use std::collections::HashMap;
use std::io;
use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime};

use guest_agent::v1alpha1::guest_service_client::GuestServiceClient;
use guest_agent::v1alpha1::{
    EntryKind, ExecOutputGone, ExecRecord, ExecRequest, ExecStatus, FileChanged, FileEntry,
    HealthRequest, HelloRequest, Ids, ListFilesRequest, OutputChunk, OutputStream,
    PatchFileRequest, PatchOutcome, ReadExecOutputRequest, ReadExecOutputResponse, ReadFileRequest,
    RemoveFileRequest, ResizeTerminalRequest, SearchFilesRequest, SignalRequest, TerminalSize,
    WriteExecInputRequest, WriteFileEnd, WriteFileRequest, WriteFileStart, WrongFileKind,
    read_exec_output_response, write_file_request,
};
use hyper_util::rt::TokioIo;
use nix::sys::resource::{Resource, getrlimit, setrlimit};
use sha2::{Digest, Sha256};
use tempfile::TempDir;
use tokio::net::{UnixListener, UnixStream};
use tokio::sync::oneshot;
use tokio::task::JoinHandle;
use tokio_stream::wrappers::UnixListenerStream;
use tonic::transport::{Channel, Endpoint};
use tonic::{Code, Streaming};
use tower::service_fn;

#[path = "support/details.rs"]
mod details;

type Result<T = ()> = std::result::Result<T, Box<dyn std::error::Error>>;

struct Harness {
    client: GuestServiceClient<Channel>,
    /// A directory for the files the tests work on; the socket is elsewhere.
    dir: TempDir,
    _socket_dir: TempDir,
    stop: Option<oneshot::Sender<()>>,
    server: JoinHandle<std::result::Result<(), guest_agent::Error>>,
}

impl Harness {
    async fn start() -> Result<Self> {
        Self::start_with(guest_agent::Config::default()).await
    }

    async fn start_with(config: guest_agent::Config) -> Result<Self> {
        // Read before the first agent of this process raises its own.
        descriptor_limit_at_start();
        let socket_dir = tempfile::tempdir()?;
        let socket = socket_dir.path().join("agent.sock");
        let incoming = UnixListenerStream::new(UnixListener::bind(&socket)?);
        let (stop, stopped) = oneshot::channel::<()>();
        let server = tokio::spawn(guest_agent::serve(incoming, config, async {
            stopped.await.ok();
        }));
        let channel = Endpoint::try_from("http://agent.invalid")?
            .connect_with_connector(service_fn(move |_| {
                let socket = socket.clone();
                async move { Ok::<_, io::Error>(TokioIo::new(UnixStream::connect(socket).await?)) }
            }))
            .await?;
        Ok(Self {
            client: GuestServiceClient::new(channel),
            dir: tempfile::tempdir()?,
            _socket_dir: socket_dir,
            stop: Some(stop),
            server,
        })
    }

    fn path(&self, name: &str) -> PathBuf {
        self.dir.path().join(name)
    }

    async fn exec(&mut self, id: &str, argv: &[&str]) -> Result<ExecRecord> {
        self.exec_with(id, argv, HashMap::new(), "").await
    }

    async fn exec_with(
        &mut self,
        id: &str,
        argv: &[&str],
        env: HashMap<String, String>,
        working_dir: &str,
    ) -> Result<ExecRecord> {
        let response = self
            .client
            .exec(ExecRequest {
                exec_id: id.into(),
                argv: argv.iter().map(|a| (*a).to_owned()).collect(),
                env,
                working_dir: working_dir.into(),
                ..ExecRequest::default()
            })
            .await?;
        Ok(response.into_inner().record.ok_or("no record")?)
    }

    /// Read the output after an offset until the stream ends with the final record.
    async fn output(&mut self, id: &str, after: u64) -> Result<(Vec<OutputChunk>, ExecRecord)> {
        let mut stream = self
            .client
            .read_exec_output(ReadExecOutputRequest {
                exec_id: id.into(),
                after_offset: after,
                ..ReadExecOutputRequest::default()
            })
            .await?
            .into_inner();
        collect_output(&mut stream).await
    }

    async fn output_from_the_start(
        &mut self,
        id: &str,
    ) -> Result<Streaming<ReadExecOutputResponse>> {
        self.tail(id, 0).await
    }

    /// Open the output stream starting `tail` bytes before the end of what is held.
    async fn tail(&mut self, id: &str, tail: u64) -> Result<Streaming<ReadExecOutputResponse>> {
        Ok(self
            .client
            .read_exec_output(ReadExecOutputRequest {
                exec_id: id.into(),
                tail_bytes: tail,
                ..ReadExecOutputRequest::default()
            })
            .await?
            .into_inner())
    }

    async fn write(&mut self, path: &Path, content: &[u8]) -> Result {
        let digest = digest_of(content);
        self.write_parts(path, content, &digest).await
    }

    async fn write_parts(&mut self, path: &Path, content: &[u8], digest: &str) -> Result {
        Ok(self.write_as(path, content, digest, None).await?)
    }

    /// A write that names the owner of what it creates.
    async fn write_as(
        &mut self,
        path: &Path,
        content: &[u8],
        digest: &str,
        owner: Option<Ids>,
    ) -> std::result::Result<(), tonic::Status> {
        let mut parts = vec![WriteFileRequest {
            part: Some(write_file_request::Part::Start(WriteFileStart {
                container: String::new(),
                path: path.to_str().unwrap_or_default().into(),
                owner,
            })),
        }];
        parts.extend(content.chunks(10).map(|chunk| WriteFileRequest {
            part: Some(write_file_request::Part::Chunk(chunk.to_vec())),
        }));
        parts.push(WriteFileRequest {
            part: Some(write_file_request::Part::End(WriteFileEnd {
                digest: digest.into(),
            })),
        });
        self.client.write_file(tokio_stream::iter(parts)).await?;
        Ok(())
    }

    async fn read(&mut self, path: &Path) -> std::result::Result<Vec<Vec<u8>>, tonic::Status> {
        let mut stream = self
            .client
            .read_file(ReadFileRequest {
                container: String::new(),
                path: path.to_str().unwrap_or_default().into(),
            })
            .await?
            .into_inner();
        let mut chunks = Vec::new();
        while let Some(message) = stream.message().await? {
            chunks.push(message.chunk);
        }
        Ok(chunks)
    }

    async fn patch(
        &mut self,
        path: &Path,
        base: &[u8],
        expected: &[u8],
        diff: &str,
    ) -> std::result::Result<PatchOutcome, tonic::Status> {
        self.patch_as(path, base, expected, diff, None).await
    }

    /// A patch that names the owner of the file it writes.
    async fn patch_as(
        &mut self,
        path: &Path,
        base: &[u8],
        expected: &[u8],
        diff: &str,
        owner: Option<Ids>,
    ) -> std::result::Result<PatchOutcome, tonic::Status> {
        let response = self
            .client
            .patch_file(PatchFileRequest {
                container: String::new(),
                path: path.to_str().unwrap_or_default().into(),
                base_digest: digest_of(base),
                expected_digest: digest_of(expected),
                patch: diff.as_bytes().to_vec(),
                owner,
            })
            .await?;
        Ok(response.into_inner().outcome())
    }

    async fn remove(&mut self, path: &Path) -> std::result::Result<(), tonic::Status> {
        self.client
            .remove_file(RemoveFileRequest {
                container: String::new(),
                path: path.to_str().unwrap_or_default().into(),
            })
            .await?;
        Ok(())
    }

    /// The messages of a listing, each as its run of entries.
    async fn list(
        &mut self,
        path: &Path,
    ) -> std::result::Result<Vec<Vec<FileEntry>>, tonic::Status> {
        let mut stream = self
            .client
            .list_files(ListFilesRequest {
                container: String::new(),
                path: path.to_str().unwrap_or_default().into(),
            })
            .await?
            .into_inner();
        let mut runs = Vec::new();
        while let Some(message) = stream.message().await? {
            runs.push(message.entries);
        }
        Ok(runs)
    }

    /// The matches of a search, flattened across the messages of its stream.
    async fn search(
        &mut self,
        path: &Path,
        pattern: &str,
    ) -> std::result::Result<Vec<FileEntry>, tonic::Status> {
        let mut stream = self
            .client
            .search_files(SearchFilesRequest {
                container: String::new(),
                path: path.to_str().unwrap_or_default().into(),
                pattern: pattern.into(),
            })
            .await?
            .into_inner();
        let mut matches = Vec::new();
        while let Some(message) = stream.message().await? {
            matches.extend(message.matches);
        }
        Ok(matches)
    }
}

async fn collect_output(
    stream: &mut Streaming<guest_agent::v1alpha1::ReadExecOutputResponse>,
) -> Result<(Vec<OutputChunk>, ExecRecord)> {
    let mut chunks = Vec::new();
    while let Some(message) = stream.message().await? {
        match message.part.ok_or("empty part")? {
            read_exec_output_response::Part::Chunk(chunk) => chunks.push(chunk),
            read_exec_output_response::Part::Record(record) => return Ok((chunks, record)),
        }
    }
    Err("the stream ended without a record".into())
}

fn digest_of(content: &[u8]) -> String {
    let hex: String = Sha256::digest(content)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    format!("sha256:{hex}")
}

/// One stream's bytes out of the chunks.
fn stream_bytes(chunks: &[OutputChunk], stream: OutputStream) -> Vec<u8> {
    chunks
        .iter()
        .filter(|c| c.stream() == stream)
        .flat_map(|c| c.data.clone())
        .collect()
}

fn code(error: &(dyn std::error::Error + 'static)) -> Option<Code> {
    error
        .downcast_ref::<tonic::Status>()
        .map(tonic::Status::code)
}

const SH: &str = "/bin/sh";

#[tokio::test]
async fn exec_reports_output_per_stream_and_the_exit_code() -> Result {
    let mut h = Harness::start().await?;
    let started = h
        .exec("e1", &[SH, "-c", "echo out; echo err >&2; exit 3"])
        .await?;
    assert_eq!(started.status(), ExecStatus::Started);

    let (chunks, record) = h.output("e1", 0).await?;

    assert_eq!(stream_bytes(&chunks, OutputStream::Stdout), b"out\n");
    assert_eq!(stream_bytes(&chunks, OutputStream::Stderr), b"err\n");
    // One sequence: each chunk starts where the previous one ended.
    let mut next = 0;
    for chunk in &chunks {
        assert_eq!(chunk.offset, next);
        next += chunk.data.len() as u64;
    }
    assert_eq!(next, 8);
    assert_eq!(record.status(), ExecStatus::Exited);
    assert_eq!(record.exit_code, 3);
    assert_eq!(record.term_signal, 0);
    Ok(())
}

#[tokio::test]
async fn an_exited_command_carries_the_guest_clock_between_before_its_end_and_after_its_reap()
-> Result {
    let mut h = Harness::start().await?;
    let dir = tempfile::tempdir()?;
    let flag = dir.path().join("end-now");
    let script = format!("while [ ! -e {} ]; do sleep 0.02; done", flag.display());
    let started = h.exec("e1", &[SH, "-c", &script]).await?;
    // A command that runs has no end time yet.
    assert_eq!(started.status(), ExecStatus::Started);
    assert_eq!(started.ended_at, None);

    let before = SystemTime::now();
    std::fs::write(&flag, "")?;
    let (_, record) = h.output("e1", 0).await?;
    let after = SystemTime::now();

    assert_eq!(record.status(), ExecStatus::Exited);
    let ended = SystemTime::try_from(record.ended_at.ok_or("an exited record has no ended_at")?)?;
    assert!(
        before <= ended,
        "ended_at {ended:?} is before the end {before:?}"
    );
    assert!(
        ended <= after,
        "ended_at {ended:?} is after the reap {after:?}"
    );
    Ok(())
}

#[tokio::test]
async fn a_command_that_did_not_start_has_no_end_time() -> Result {
    let mut h = Harness::start().await?;

    let record = h.exec("e1", &["/nonexistent/program"]).await?;

    assert_eq!(record.status(), ExecStatus::NotStarted);
    assert_eq!(record.ended_at, None);
    Ok(())
}

#[tokio::test]
async fn exec_uses_exactly_the_given_environment_and_working_directory() -> Result {
    let mut h = Harness::start().await?;
    let dir = h.dir.path().canonicalize()?;
    let env = HashMap::from([("GREETING".to_owned(), "hello".to_owned())]);
    h.exec_with(
        "e1",
        &[SH, "-c", "echo $GREETING; echo ${HOME:-unset}; pwd"],
        env,
        dir.to_str().ok_or("dir")?,
    )
    .await?;

    let (chunks, record) = h.output("e1", 0).await?;

    let out = String::from_utf8(stream_bytes(&chunks, OutputStream::Stdout))?;
    assert_eq!(out, format!("hello\nunset\n{}\n", dir.display()));
    assert_eq!(record.exit_code, 0);
    Ok(())
}

#[tokio::test]
async fn repeating_exec_with_the_same_id_does_not_run_the_command_again() -> Result {
    let mut h = Harness::start().await?;
    let log = h.path("log");
    let script = format!("echo ran >> {}", log.display());
    h.exec("e1", &[SH, "-c", &script]).await?;
    let (_, finished) = h.output("e1", 0).await?;

    let repeat = h.exec("e1", &[SH, "-c", &script]).await?;

    // Give a second run, if one started, time to append before the log is read.
    tokio::time::sleep(std::time::Duration::from_millis(300)).await;
    assert_eq!(std::fs::read_to_string(&log)?, "ran\n");
    assert_eq!(repeat, finished);
    // Control: a new ID runs the same command, so the log would show a second run.
    h.exec("e2", &[SH, "-c", &script]).await?;
    h.output("e2", 0).await?;
    assert_eq!(std::fs::read_to_string(&log)?, "ran\nran\n");
    Ok(())
}

#[tokio::test]
async fn a_command_that_cannot_start_is_recorded_and_repeats_the_same() -> Result {
    let mut h = Harness::start().await?;

    let first = h.exec("e1", &["/nonexistent/program"]).await?;
    let repeat = h.exec("e1", &["/nonexistent/program"]).await?;

    assert_eq!(first.status(), ExecStatus::NotStarted);
    assert!(first.reason.contains("/nonexistent/program"));
    assert_eq!(repeat, first);
    let (chunks, record) = h.output("e1", 0).await?;
    assert!(chunks.is_empty());
    assert_eq!(record, first);
    Ok(())
}

#[tokio::test]
async fn output_resumes_after_an_offset_inside_a_chunk() -> Result {
    let mut h = Harness::start().await?;
    h.exec("e1", &[SH, "-c", "printf 'hello world'"]).await?;
    h.output("e1", 0).await?;

    let (chunks, record) = h.output("e1", 6).await?;

    assert_eq!(chunks.len(), 1);
    assert_eq!(chunks[0].offset, 6);
    assert_eq!(chunks[0].data, b"world");
    assert_eq!(record.status(), ExecStatus::Exited);
    let past_the_end = h
        .client
        .read_exec_output(ReadExecOutputRequest {
            exec_id: "e1".into(),
            after_offset: 99,
            ..ReadExecOutputRequest::default()
        })
        .await
        .err()
        .ok_or("a read past the end was accepted")?;
    assert_eq!(past_the_end.code(), Code::InvalidArgument);
    Ok(())
}

#[tokio::test]
async fn output_follows_a_running_command_until_it_ends() -> Result {
    let mut h = Harness::start().await?;
    h.exec("e1", &[SH, "-c", "echo first; sleep 0.3; echo second"])
        .await?;

    let (chunks, record) = h.output("e1", 0).await?;

    assert_eq!(
        stream_bytes(&chunks, OutputStream::Stdout),
        b"first\nsecond\n"
    );
    assert_eq!(record.status(), ExecStatus::Exited);
    Ok(())
}

#[tokio::test]
async fn a_tail_of_a_running_command_starts_before_the_end_and_follows_new_output() -> Result {
    let mut h = Harness::start().await?;
    let flag = h.path("go");
    h.exec(
        "e1",
        &[
            SH,
            "-c",
            &format!(
                "printf 0123456789; while [ ! -e {} ]; do sleep 0.05; done; printf more",
                flag.display()
            ),
        ],
    )
    .await?;
    // Read until the first ten bytes are held, so the tail is taken with the command still running.
    let mut held = h.output_from_the_start("e1").await?;
    let mut seen = 0;
    while seen < 10 {
        match held.message().await?.ok_or("the stream ended")?.part {
            Some(read_exec_output_response::Part::Chunk(chunk)) => seen += chunk.data.len(),
            _ => return Err("the command ended early".into()),
        }
    }
    let mut stream = h.tail("e1", 4).await?;
    std::fs::write(&flag, "")?;

    let (chunks, record) = collect_output(&mut stream).await?;

    assert_eq!(chunks[0].offset, 6);
    assert_eq!(stream_bytes(&chunks, OutputStream::Stdout), b"6789more");
    assert_eq!(record.status(), ExecStatus::Exited);
    Ok(())
}

#[tokio::test]
async fn a_tail_of_an_ended_command_is_its_last_bytes_with_their_offsets() -> Result {
    let mut h = Harness::start().await?;
    h.exec("e1", &[SH, "-c", "printf 'hello '; printf world"])
        .await?;
    h.output("e1", 0).await?;

    let mut stream = h.tail("e1", 8).await?;
    let (chunks, record) = collect_output(&mut stream).await?;

    assert_eq!(chunks[0].offset, 3);
    assert_eq!(stream_bytes(&chunks, OutputStream::Stdout), b"lo world");
    assert_eq!(record.status(), ExecStatus::Exited);
    Ok(())
}

#[tokio::test]
async fn a_tail_larger_than_what_is_held_starts_at_the_earliest_byte_held() -> Result {
    let mut h = Harness::start_with(retention(100)).await?;
    h.exec("e1", &[SH, "-c", "head -c 1000 /dev/zero | tr '\\0' x"])
        .await?;
    // Wait for the command to end, so all 1000 bytes have been through the retention.
    let finished = tokio::time::timeout(std::time::Duration::from_secs(5), async {
        loop {
            let mut stream = h.tail("e1", 1).await?;
            match collect_output(&mut stream).await {
                Ok((_, record)) => return Ok::<_, Box<dyn std::error::Error>>(record),
                Err(_) => tokio::time::sleep(std::time::Duration::from_millis(20)).await,
            }
        }
    })
    .await??;
    assert_eq!(finished.earliest_offset, 900);

    let mut stream = h.tail("e1", 5000).await?;
    let (chunks, _) = collect_output(&mut stream).await?;

    assert_eq!(chunks[0].offset, 900);
    assert_eq!(chunks.iter().map(|c| c.data.len()).sum::<usize>(), 100);
    // Control: a tail within what is held starts that many bytes before the end.
    let mut stream = h.tail("e1", 30).await?;
    let (chunks, _) = collect_output(&mut stream).await?;
    assert_eq!(chunks[0].offset, 970);
    Ok(())
}

#[tokio::test]
async fn a_tail_with_an_offset_is_refused_and_a_tail_alone_is_accepted() -> Result {
    let mut h = Harness::start().await?;
    h.exec("e1", &[SH, "-c", "printf 0123456789"]).await?;
    h.output("e1", 0).await?;

    let refused = h
        .client
        .read_exec_output(ReadExecOutputRequest {
            container: String::new(),
            exec_id: "e1".into(),
            after_offset: 2,
            tail_bytes: 4,
        })
        .await
        .err()
        .ok_or("a tail with an offset was accepted")?;

    assert_eq!(refused.code(), Code::InvalidArgument);
    // Controls: the same offset alone, and the same tail alone, are accepted.
    let (chunks, _) = h.output("e1", 2).await?;
    assert_eq!(chunks[0].offset, 2);
    let mut stream = h.tail("e1", 4).await?;
    let (chunks, _) = collect_output(&mut stream).await?;
    assert_eq!(chunks[0].offset, 6);
    Ok(())
}

#[tokio::test]
async fn a_command_ends_even_when_a_process_it_left_behind_holds_its_output_open() -> Result {
    let mut h = Harness::start().await?;
    h.exec("e1", &[SH, "-c", "sleep 3 & echo done"]).await?;

    let (chunks, record) =
        tokio::time::timeout(std::time::Duration::from_secs(2), h.output("e1", 0)).await??;

    assert_eq!(stream_bytes(&chunks, OutputStream::Stdout), b"done\n");
    assert_eq!(record.status(), ExecStatus::Exited);
    Ok(())
}

#[tokio::test]
async fn signal_ends_a_running_command_and_the_record_names_it() -> Result {
    let mut h = Harness::start().await?;
    h.exec("e1", &["/bin/sleep", "30"]).await?;

    h.client
        .signal(SignalRequest {
            container: String::new(),
            exec_id: "e1".into(),
            signal: 15,
        })
        .await?;
    let (_, record) = h.output("e1", 0).await?;

    assert_eq!(record.status(), ExecStatus::Exited);
    assert_eq!(record.term_signal, 15);
    // The command has ended, so another signal has no process to reach.
    let again = h
        .client
        .signal(SignalRequest {
            container: String::new(),
            exec_id: "e1".into(),
            signal: 15,
        })
        .await
        .err()
        .ok_or("a signal to an ended command was accepted")?;
    assert_eq!(again.code(), Code::FailedPrecondition);
    Ok(())
}

async fn start_with_input(
    h: &mut Harness,
    id: &str,
    argv: &[&str],
    timeout_seconds: u32,
) -> Result {
    h.client
        .exec(ExecRequest {
            exec_id: id.into(),
            argv: argv.iter().map(|a| (*a).to_owned()).collect(),
            stdin: true,
            timeout_seconds,
            ..ExecRequest::default()
        })
        .await?;
    Ok(())
}

async fn write_input(
    h: &mut Harness,
    id: &str,
    offset: u64,
    data: &[u8],
    close: bool,
) -> std::result::Result<guest_agent::v1alpha1::WriteExecInputResponse, tonic::Status> {
    Ok(h.client
        .write_exec_input(WriteExecInputRequest {
            container: String::new(),
            exec_id: id.into(),
            offset,
            data: data.to_vec(),
            close,
        })
        .await?
        .into_inner())
}

#[tokio::test]
async fn input_written_after_the_start_reaches_the_command_and_a_repeat_writes_nothing_twice()
-> Result {
    let mut h = Harness::start().await?;
    start_with_input(&mut h, "e1", &["/bin/cat"], 0).await?;

    let first = write_input(&mut h, "e1", 0, b"abc", false).await?;
    assert_eq!(first.accepted_offset, 3);
    // The same write again, and one that overlaps it, add only what is new.
    assert_eq!(
        write_input(&mut h, "e1", 0, b"abc", false)
            .await?
            .accepted_offset,
        3
    );
    assert_eq!(
        write_input(&mut h, "e1", 1, b"bcdef", false)
            .await?
            .accepted_offset,
        6
    );
    let gap = write_input(&mut h, "e1", 9, b"x", false)
        .await
        .err()
        .ok_or("a write past the end of the input was accepted")?;
    assert_eq!(gap.code(), Code::InvalidArgument);

    let closed = write_input(&mut h, "e1", 6, b"\n", true).await?;
    assert!(closed.closed);
    // A repeat of the close succeeds; a byte after it does not.
    assert!(write_input(&mut h, "e1", 7, b"", true).await?.closed);
    let late = write_input(&mut h, "e1", 7, b"x", false)
        .await
        .err()
        .ok_or("a write after the close was accepted")?;
    assert_eq!(late.code(), Code::FailedPrecondition);

    let (chunks, record) = h.output("e1", 0).await?;
    assert_eq!(stream_bytes(&chunks, OutputStream::Stdout), b"abcdef\n");
    assert_eq!(record.status(), ExecStatus::Exited);
    assert_eq!(record.exit_code, 0);
    Ok(())
}

#[tokio::test]
async fn only_so_many_commands_run_at_once() -> Result {
    let mut h = Harness::start().await?;
    for n in 0..16 {
        start_with_input(&mut h, &format!("s{n}"), &["/bin/sleep", "30"], 0).await?;
    }
    let refused = start_with_input(&mut h, "s16", &["/bin/sleep", "30"], 0)
        .await
        .err()
        .ok_or("a seventeenth command started")?;
    assert!(
        refused.to_string().contains("resource exhausted"),
        "{refused}"
    );
    // A command without an input is held to it too, and a repeat of a start is not new.
    let plain = h
        .exec("plain", &["/bin/sleep", "30"])
        .await
        .err()
        .ok_or("a seventeenth command without an input started")?;
    assert!(plain.to_string().contains("resource exhausted"), "{plain}");
    start_with_input(&mut h, "s0", &["/bin/sleep", "30"], 0).await?;
    Ok(())
}

#[tokio::test]
async fn the_entrypoint_is_not_one_of_the_commands_the_bound_counts() -> Result {
    let mut h = Harness::start().await?;
    h.exec("entrypoint", &["/bin/sleep", "30"]).await?;
    for n in 0..16 {
        start_with_input(&mut h, &format!("s{n}"), &["/bin/sleep", "30"], 0).await?;
    }
    let refused = h
        .exec("s16", &["/bin/sleep", "30"])
        .await
        .err()
        .ok_or("a seventeenth command started beside the entrypoint")?;
    assert!(
        refused.to_string().contains("resource exhausted"),
        "{refused}"
    );
    Ok(())
}

/// Start `script` under `sh`, with a process group of its own when `grouped`.
async fn start_shell(
    h: &mut Harness,
    id: &str,
    script: &str,
    grouped: bool,
) -> std::result::Result<(), tonic::Status> {
    h.client
        .exec(ExecRequest {
            exec_id: id.into(),
            argv: vec!["/bin/sh".into(), "-c".into(), script.into()],
            stdin: true,
            process_group: grouped,
            additional_gids: Vec::new(),
            ..ExecRequest::default()
        })
        .await?;
    Ok(())
}

async fn send(h: &mut Harness, id: &str, signal: i32) -> std::result::Result<(), tonic::Status> {
    h.client
        .signal(SignalRequest {
            exec_id: id.into(),
            signal,
            ..SignalRequest::default()
        })
        .await?;
    Ok(())
}

/// The process ID a command wrote as the first line of its output.
async fn first_line_id(h: &mut Harness, id: &str) -> Result<i32> {
    let mut stream = h.output_from_the_start(id).await?;
    let mut read = Vec::new();
    while !read.contains(&b'\n') {
        let message = stream.message().await?.ok_or("the output ended early")?;
        if let Some(read_exec_output_response::Part::Chunk(chunk)) = message.part {
            read.extend_from_slice(&chunk.data);
        }
    }
    Ok(std::str::from_utf8(&read)?
        .lines()
        .next()
        .ok_or("no line")?
        .parse()?)
}

/// Whether the process runs: a zombie nobody reaped yet has ended.
fn runs(pid: i32) -> bool {
    std::fs::read_to_string(format!("/proc/{pid}/stat")).is_ok_and(|stat| {
        stat.rsplit_once(") ")
            .is_some_and(|(_, rest)| !rest.starts_with('Z'))
    })
}

async fn ends(pid: i32) -> Result {
    for _ in 0..500 {
        if !runs(pid) {
            return Ok(());
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    Err(format!("process {pid} still runs").into())
}

const SIGKILL: i32 = 9;
const SIGTERM: i32 = 15;

/// The soft limit of descriptors this process had before its first agent. It is lowered first, so
/// that a host whose limit is already high still shows whether the agent raises it.
fn descriptor_limit_at_start() -> u64 {
    static LIMIT: std::sync::OnceLock<u64> = std::sync::OnceLock::new();
    *LIMIT.get_or_init(|| {
        let (soft, hard) = getrlimit(Resource::RLIMIT_NOFILE).unwrap_or_default();
        let lowered = soft.min(4096);
        setrlimit(Resource::RLIMIT_NOFILE, lowered, hard).map_or(soft, |()| lowered)
    })
}

/// The test's descriptors that serve these processes: the other ends of their standard streams and
/// their pidfds. Tests running beside this one hold none of them.
fn descriptors_of(pids: &[i32]) -> Result<usize> {
    let mut pipes = std::collections::HashSet::new();
    for pid in pids {
        for fd in 0..3 {
            let link = std::fs::read_link(format!("/proc/{pid}/fd/{fd}"))?;
            if link.to_string_lossy().starts_with("pipe:") {
                pipes.insert(link);
            }
        }
    }
    let mut held = 0;
    for entry in std::fs::read_dir("/proc/self/fd")? {
        let entry = entry?;
        // A descriptor another test closed since the directory was read is not one of these.
        let Ok(link) = std::fs::read_link(entry.path()) else {
            continue;
        };
        if pipes.contains(&link) {
            held += 1;
        } else if link.to_string_lossy().contains("pidfd") {
            let number = entry.file_name();
            let info =
                std::fs::read_to_string(format!("/proc/self/fdinfo/{}", number.to_string_lossy()))
                    .unwrap_or_default();
            let pid = info.lines().find_map(|line| line.strip_prefix("Pid:"));
            if pid
                .and_then(|p| p.trim().parse().ok())
                .is_some_and(|p| pids.contains(&p))
            {
                held += 1;
            }
        }
    }
    Ok(held)
}

#[tokio::test]
async fn a_signal_reaches_the_whole_group_of_a_command_started_with_one() -> Result {
    let mut h = Harness::start().await?;
    start_shell(&mut h, "g1", "sleep 30 & echo $!; wait", true).await?;
    let child = first_line_id(&mut h, "g1").await?;
    send(&mut h, "g1", SIGTERM).await?;
    ends(child).await?;
    let (_, record) = h.output("g1", 0).await?;
    assert_eq!(record.term_signal, SIGTERM);
    Ok(())
}

#[tokio::test]
async fn a_signal_reaches_the_group_after_its_command_has_ended() -> Result {
    let mut h = Harness::start().await?;
    start_shell(&mut h, "g1", "sleep 30 & echo $!", true).await?;
    let child = first_line_id(&mut h, "g1").await?;
    let (_, record) = h.output("g1", 0).await?;
    assert_eq!(record.status(), ExecStatus::Exited);
    assert!(runs(child));
    send(&mut h, "g1", SIGKILL).await?;
    ends(child).await?;
    // Once the group is empty there is nothing to signal.
    for _ in 0..500 {
        if let Err(status) = send(&mut h, "g1", SIGKILL).await {
            assert_eq!(status.code(), Code::FailedPrecondition);
            return Ok(());
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    Err("an empty group still took a signal".into())
}

#[tokio::test]
async fn a_signal_reaches_the_first_process_alone_of_a_command_started_without_a_group() -> Result {
    let mut h = Harness::start().await?;
    start_shell(&mut h, "p1", "sleep 3 & echo $!; wait", false).await?;
    let child = first_line_id(&mut h, "p1").await?;
    send(&mut h, "p1", SIGKILL).await?;
    let (_, record) = h.output("p1", 0).await?;
    assert_eq!(record.term_signal, SIGKILL);
    assert!(runs(child));
    Ok(())
}

#[tokio::test]
async fn commands_with_a_group_leave_the_others_their_places() -> Result {
    let mut h = Harness::start().await?;
    let mut pids = Vec::new();
    for n in 0..192 {
        let id = format!("g{n}");
        start_shell(&mut h, &id, "echo $$; exec sleep 30", true).await?;
        pids.push(first_line_id(&mut h, &id).await?);
    }
    // Five each at most, its pipes and two pidfds, which more than one root's worth of commands
    // takes past the kernel's default, so the agent raises its own limit.
    let held = descriptors_of(&pids)?;
    assert!(held <= 5 * 192, "192 commands hold {held} descriptors");
    let refused = start_shell(&mut h, "g192", "exec sleep 30", true)
        .await
        .err()
        .ok_or("a 193rd command with a group started")?;
    assert_eq!(refused.code(), Code::ResourceExhausted);
    for n in 0..16 {
        start_shell(&mut h, &format!("p{n}"), "exec sleep 30", false).await?;
    }
    for n in 0..192 {
        send(&mut h, &format!("g{n}"), SIGKILL).await?;
    }
    for n in 0..16 {
        send(&mut h, &format!("p{n}"), SIGKILL).await?;
    }
    Ok(())
}

#[tokio::test]
async fn the_agent_raises_its_descriptor_limit_and_a_command_keeps_the_one_it_had() -> Result {
    let mut h = Harness::start().await?;
    start_shell(&mut h, "l1", "ulimit -n", false).await?;
    let (chunks, _) = h.output("l1", 0).await?;
    let stdout: Vec<u8> = chunks.into_iter().flat_map(|chunk| chunk.data).collect();
    assert_eq!(
        String::from_utf8_lossy(&stdout).trim(),
        descriptor_limit_at_start().to_string()
    );
    // To what the agent asks for, or without the privilege for that to the hard limit.
    let (raised, hard) = getrlimit(Resource::RLIMIT_NOFILE)?;
    assert!(
        raised >= hard.min(65536),
        "the agent left the limit at {raised}"
    );
    Ok(())
}

#[tokio::test]
async fn a_time_limit_ends_the_whole_group_of_a_command() -> Result {
    let mut h = Harness::start().await?;
    start_shell_limited(&mut h, "t1", "sleep 30 & echo $!; wait", 1).await?;
    let child = first_line_id(&mut h, "t1").await?;
    let (_, record) = h.output("t1", 0).await?;
    assert!(record.timed_out);
    ends(child).await
}

#[tokio::test]
async fn a_time_limit_ends_what_a_command_left_in_its_group() -> Result {
    let mut h = Harness::start().await?;
    start_shell_limited(&mut h, "t1", "sleep 30 >/dev/null 2>&1 & echo $!", 2).await?;
    let child = first_line_id(&mut h, "t1").await?;
    let (_, record) = h.output("t1", 0).await?;
    assert_eq!(record.status(), ExecStatus::Exited);
    assert!(!record.timed_out);
    assert!(runs(child), "the limit has not passed");
    ends(child).await
}

#[tokio::test]
async fn a_signal_reaches_the_group_of_a_command_on_a_terminal() -> Result {
    let mut h = Harness::start().await?;
    h.client
        .exec(ExecRequest {
            exec_id: "t1".into(),
            argv: vec![
                SH.into(),
                "-c".into(),
                "trap '' HUP; sleep 30 & echo $!; wait".into(),
            ],
            terminal: Some(TerminalSize {
                rows: 24,
                columns: 80,
            }),
            process_group: true,
            additional_gids: Vec::new(),
            ..ExecRequest::default()
        })
        .await?;
    let child = first_line_id(&mut h, "t1").await?;
    send(&mut h, "t1", SIGKILL).await?;
    ends(child).await
}

/// `start_shell` with a process group of its own and a time limit.
async fn start_shell_limited(h: &mut Harness, id: &str, script: &str, seconds: u32) -> Result {
    h.client
        .exec(ExecRequest {
            exec_id: id.into(),
            argv: vec!["/bin/sh".into(), "-c".into(), script.into()],
            stdin: true,
            process_group: true,
            additional_gids: Vec::new(),
            timeout_seconds: seconds,
            ..ExecRequest::default()
        })
        .await?;
    Ok(())
}

#[tokio::test]
async fn what_is_kept_of_commands_with_a_group_is_bounded() -> Result {
    let mut h = Harness::start().await?;
    let kept: u64 = 256 * 1024;
    let script = "head -c 1048576 /dev/zero";
    start_shell(&mut h, "g0", script, true).await?;
    // A follower that falls behind what is kept is ended, so follow again until the end is read.
    let mut followed = Err("the output was not followed".into());
    for _ in 0..100 {
        followed = collect_output(&mut h.tail("g0", 1).await?).await;
        if followed.is_ok() {
            break;
        }
    }
    let (_, record) = followed?;
    assert_eq!(record.earliest_offset, 1_048_576 - kept);
    // The output of the oldest is dropped once 128 more have ended.
    for n in 1..=129 {
        let id = format!("g{n}");
        start_shell(&mut h, &id, "echo x", true).await?;
        collect_output(&mut h.tail(&id, 1).await?).await?;
    }
    let (_, record) = collect_output(&mut h.tail("g0", 1).await?).await?;
    assert_eq!(record.earliest_offset, 1_048_576);
    // A reader that had not taken it is told the bytes are gone, and from where output is held.
    let gone = h
        .client
        .read_exec_output(ReadExecOutputRequest {
            exec_id: "g0".into(),
            ..ReadExecOutputRequest::default()
        })
        .await
        .err()
        .ok_or("dropped output was read")?;
    assert_eq!(gone.code(), Code::OutOfRange);
    Ok(())
}

#[tokio::test]
async fn input_to_a_command_started_without_one_or_already_ended_is_refused() -> Result {
    let mut h = Harness::start().await?;
    h.exec("plain", &["/bin/sleep", "30"]).await?;
    let none = write_input(&mut h, "plain", 0, b"x", false)
        .await
        .err()
        .ok_or("input to a command with none was accepted")?;
    assert_eq!(none.code(), Code::FailedPrecondition);

    start_with_input(&mut h, "short", &["/bin/true"], 0).await?;
    h.output("short", 0).await?;
    let ended = write_input(&mut h, "short", 0, b"x", false)
        .await
        .err()
        .ok_or("input to an ended command was accepted")?;
    assert_eq!(ended.code(), Code::FailedPrecondition);

    let absent = write_input(&mut h, "nope", 0, b"x", false)
        .await
        .err()
        .ok_or("input to an unknown exec was accepted")?;
    assert_eq!(absent.code(), Code::NotFound);
    Ok(())
}

#[tokio::test]
async fn a_command_past_its_time_limit_is_killed_and_the_record_says_so() -> Result {
    let mut h = Harness::start().await?;
    start_with_input(&mut h, "slow", &["/bin/sleep", "30"], 1).await?;

    let (_, record) = h.output("slow", 0).await?;

    assert_eq!(record.status(), ExecStatus::Exited);
    assert_eq!(record.term_signal, 9);
    assert!(record.timed_out);
    // A command that ends by itself is not marked.
    h.exec("quick", &["/bin/true"]).await?;
    let (_, quick) = h.output("quick", 0).await?;
    assert!(!quick.timed_out);
    Ok(())
}

#[tokio::test]
async fn exec_refuses_a_request_that_names_no_command_or_no_id() -> Result {
    let mut h = Harness::start().await?;
    let no_command = h.exec("e1", &[]).await.err().ok_or("empty argv")?;
    let no_id = h.exec("", &["/bin/true"]).await.err().ok_or("empty id")?;
    let unknown = h
        .client
        .read_exec_output(ReadExecOutputRequest {
            exec_id: "nope".into(),
            after_offset: 0,
            ..ReadExecOutputRequest::default()
        })
        .await
        .err()
        .ok_or("unknown exec")?;

    assert_eq!(code(&*no_command), Some(Code::InvalidArgument));
    assert_eq!(code(&*no_id), Some(Code::InvalidArgument));
    assert_eq!(unknown.code(), Code::NotFound);
    // None of these is a condition a client acts on beyond its code.
    assert!(details::detail_types(&unknown).is_empty());
    // Control: the same ID with a command is started, and its output is then readable.
    let accepted = h.exec("e1", &["/bin/true"]).await?;
    assert_eq!(accepted.status(), ExecStatus::Started);
    assert_eq!(h.output("e1", 0).await?.1.status(), ExecStatus::Exited);
    Ok(())
}

#[tokio::test]
async fn ended_at_is_the_reap_and_not_the_end_of_the_drain_of_pipes_the_command_outlived() -> Result
{
    let mut h = Harness::start().await?;
    // The shell exits at once; the background sleep holds the output pipes for the drain grace.
    let before = SystemTime::now();
    h.exec("e1", &[SH, "-c", "sleep 3 & echo started"]).await?;
    let (_, record) = h.output("e1", 0).await?;
    let after = SystemTime::now();

    assert_eq!(record.status(), ExecStatus::Exited);
    let ended = SystemTime::try_from(record.ended_at.ok_or("an exited record has no ended_at")?)?;
    assert!(before <= ended, "ended_at {ended:?} is before the start");
    // The record became final a drain grace (one second) after the reap, so a time stamped when
    // the output drained would be that far from the reap.
    let drain = after.duration_since(ended)?;
    assert!(
        drain >= std::time::Duration::from_millis(500),
        "ended_at {ended:?} is only {drain:?} before the record was final at {after:?}"
    );
    Ok(())
}

#[tokio::test]
async fn a_signal_after_the_command_was_reaped_does_not_reach_a_process_id() -> Result {
    let mut h = Harness::start().await?;
    // The shell exits at once; the background sleep holds the output pipes for the drain grace.
    h.exec("e1", &[SH, "-c", "sleep 2 & echo started"]).await?;
    let mut stream = h
        .client
        .read_exec_output(ReadExecOutputRequest {
            exec_id: "e1".into(),
            after_offset: 0,
            ..ReadExecOutputRequest::default()
        })
        .await?
        .into_inner();
    let first = stream.message().await?.ok_or("no output")?;
    assert!(matches!(
        first.part,
        Some(read_exec_output_response::Part::Chunk(_))
    ));
    // The shell is reaped by now; the record is not final, as the pipes are still open.
    tokio::time::sleep(std::time::Duration::from_millis(200)).await;

    let late = h
        .client
        .signal(SignalRequest {
            container: String::new(),
            exec_id: "e1".into(),
            signal: 15,
        })
        .await
        .err()
        .ok_or("a signal to a reaped command was sent")?;

    assert_eq!(late.code(), Code::FailedPrecondition);
    // Control: a command that is still running takes the same signal.
    h.exec("e2", &["/bin/sleep", "30"]).await?;
    h.client
        .signal(SignalRequest {
            container: String::new(),
            exec_id: "e2".into(),
            signal: 15,
        })
        .await?;
    assert_eq!(h.output("e2", 0).await?.1.term_signal, 15);
    Ok(())
}

#[tokio::test]
async fn two_starts_of_one_id_at_once_run_the_command_once() -> Result {
    let mut h = Harness::start().await?;
    let log = h.path("log");
    let script = format!("echo ran >> {}", log.display());
    let request = || ExecRequest {
        exec_id: "e1".into(),
        argv: vec![SH.into(), "-c".into(), script.clone()],
        env: HashMap::new(),
        working_dir: String::new(),
        ..ExecRequest::default()
    };
    let (mut a, mut b) = (h.client.clone(), h.client.clone());

    let (first, second) = tokio::join!(a.exec(request()), b.exec(request()));

    assert_eq!(first?.into_inner().record.ok_or("record")?.exec_id, "e1");
    assert_eq!(second?.into_inner().record.ok_or("record")?.exec_id, "e1");
    h.output("e1", 0).await?;
    tokio::time::sleep(std::time::Duration::from_millis(300)).await;
    assert_eq!(std::fs::read_to_string(&log)?, "ran\n");
    Ok(())
}

fn retention(bytes: u64) -> guest_agent::Config {
    guest_agent::Config {
        exec_output_retention: bytes,
        ..guest_agent::Config::default()
    }
}

#[tokio::test]
async fn output_older_than_the_retention_is_refused_with_the_earliest_offset_held() -> Result {
    let mut h = Harness::start_with(retention(100)).await?;
    // 1000 bytes in one stream: only the newest 100 are held.
    h.exec("e1", &[SH, "-c", "head -c 1000 /dev/zero | tr '\\0' x"])
        .await?;
    // Reading from 900 is refused as past the end until the output exists, so retry until it does.
    let finished = tokio::time::timeout(std::time::Duration::from_secs(5), async {
        loop {
            match h.output("e1", 900).await {
                Ok((_, record)) => return Ok(record),
                Err(e) if code(&*e) == Some(Code::InvalidArgument) => {
                    tokio::time::sleep(std::time::Duration::from_millis(20)).await;
                }
                Err(e) => return Err(e),
            }
        }
    })
    .await??;
    assert_eq!(finished.earliest_offset, 900);

    let old = h
        .client
        .read_exec_output(ReadExecOutputRequest {
            exec_id: "e1".into(),
            after_offset: 10,
            ..ReadExecOutputRequest::default()
        })
        .await
        .err()
        .ok_or("a read of dropped output was accepted")?;

    assert_eq!(old.code(), Code::OutOfRange);
    // The earliest offset is read from the detail and not from the message.
    let gone: ExecOutputGone = details::detail(&old).ok_or("no ExecOutputGone detail")?;
    assert_eq!(gone.earliest_offset, 900);
    assert_eq!(
        details::detail_types(&old),
        ["mica.guest.v1alpha1.ExecOutputGone"]
    );
    // Control: a read at the earliest held offset, and one inside the held range, succeed.
    let (chunks, record) = h.output("e1", 900).await?;
    assert_eq!(chunks.iter().map(|c| c.data.len()).sum::<usize>(), 100);
    assert_eq!(chunks[0].offset, 900);
    assert_eq!(record.status(), ExecStatus::Exited);
    let (chunks, _) = h.output("e1", 950).await?;
    assert_eq!(chunks[0].offset, 950);
    Ok(())
}

#[tokio::test]
async fn output_within_the_retention_is_all_held() -> Result {
    let mut h = Harness::start_with(retention(100)).await?;
    h.exec("e1", &[SH, "-c", "printf 'short'"]).await?;

    let (chunks, record) = h.output("e1", 0).await?;

    assert_eq!(stream_bytes(&chunks, OutputStream::Stdout), b"short");
    assert_eq!(record.earliest_offset, 0);
    Ok(())
}

/// What a client that follows a held command to its end was given.
struct Followed {
    bytes: Vec<u8>,
    record: ExecRecord,
}

impl Harness {
    /// Start a shell script whose output is held for its reader.
    async fn exec_held(&mut self, id: &str, script: &str) -> Result {
        self.client
            .exec(ExecRequest {
                exec_id: id.into(),
                argv: vec![SH.into(), "-c".into(), script.into()],
                hold_output: true,
                process_group: false,
                additional_gids: Vec::new(),
                ..ExecRequest::default()
            })
            .await?;
        Ok(())
    }

    /// Follow a held command from `after` to its record, reading again after the last byte taken
    /// each time a stream ends, and waiting `pause` before each read. It fails after a minute.
    async fn follow(&mut self, id: &str, after: u64, pause: Duration) -> Result<Followed> {
        tokio::time::timeout(
            Duration::from_secs(60),
            self.follow_to_record(id, after, pause),
        )
        .await?
    }

    async fn follow_to_record(
        &mut self,
        id: &str,
        after: u64,
        pause: Duration,
    ) -> Result<Followed> {
        let mut bytes = Vec::new();
        loop {
            tokio::time::sleep(pause).await;
            let had = bytes.len();
            let mut stream = self
                .client
                .read_exec_output(ReadExecOutputRequest {
                    exec_id: id.into(),
                    after_offset: after + bytes.len() as u64,
                    ..ReadExecOutputRequest::default()
                })
                .await?
                .into_inner();
            while let Some(message) = stream.message().await? {
                match message.part.ok_or("no part")? {
                    read_exec_output_response::Part::Chunk(chunk) => {
                        assert_eq!(chunk.offset, after + bytes.len() as u64, "no gap");
                        bytes.extend(chunk.data);
                    }
                    read_exec_output_response::Part::Record(record) => {
                        return Ok(Followed { bytes, record });
                    }
                }
            }
            // A client reads again at once, so an empty stream would have it spin.
            assert!(
                bytes.len() > had,
                "a stream ended with neither byte nor record"
            );
        }
    }

    /// Wait until `path` exists and answer whether it did within `limit`.
    async fn appears(path: &Path, limit: Duration) -> bool {
        tokio::time::timeout(limit, async {
            while !path.exists() {
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .is_ok()
    }
}

/// Numbered lines, so a byte lost, repeated or moved changes them.
fn lines(count: u32) -> Vec<u8> {
    (1..=count)
        .flat_map(|n| format!("{n}\n").into_bytes())
        .collect()
}

#[tokio::test]
async fn a_held_command_waits_for_a_slow_reader_that_gets_every_byte() -> Result {
    let mut h = Harness::start_with(retention(4096)).await?;
    let done = h.path("done");
    h.exec_held("e1", &format!("seq 1 60000; : > {}", done.display()))
        .await?;

    assert!(
        !Harness::appears(&done, Duration::from_millis(500)).await,
        "the command waits while nobody has taken its output"
    );
    let followed = h.follow("e1", 0, Duration::from_millis(1)).await?;

    assert!(
        followed.bytes == lines(60000),
        "{} bytes",
        followed.bytes.len()
    );
    assert_eq!(followed.record.status(), ExecStatus::Exited);
    assert!(done.exists());
    Ok(())
}

#[tokio::test]
async fn a_command_that_is_not_held_does_not_wait_for_a_reader() -> Result {
    let mut h = Harness::start_with(retention(4096)).await?;
    let done = h.path("done");
    h.exec(
        "e1",
        &[SH, "-c", &format!("seq 1 60000; : > {}", done.display())],
    )
    .await?;

    assert!(Harness::appears(&done, Duration::from_secs(10)).await);
    Ok(())
}

#[tokio::test]
async fn bytes_sent_to_a_reader_and_not_taken_are_still_held() -> Result {
    let mut h = Harness::start_with(retention(4096)).await?;
    h.exec_held("e1", "seq 1 60000").await?;
    // The first stream is read to its end, and its reader takes nothing.
    let mut stream = h.output_from_the_start("e1").await?;
    let mut sent = 0;
    while let Some(message) = stream.message().await? {
        if let Some(read_exec_output_response::Part::Chunk(chunk)) = message.part {
            sent += chunk.data.len();
        }
    }
    assert!(sent > 0, "the setup: the stream carried output");
    tokio::time::sleep(Duration::from_millis(200)).await;

    let followed = h.follow("e1", 0, Duration::ZERO).await?;

    assert!(
        followed.bytes == lines(60000),
        "{} bytes",
        followed.bytes.len()
    );
    Ok(())
}

#[tokio::test]
async fn the_last_output_of_a_held_command_that_ended_is_kept_for_its_reader() -> Result {
    let mut h = Harness::start_with(retention(4096)).await?;
    // It fits the retention and the pipe behind it, so the command ends with nobody reading.
    h.exec_held("e1", "seq 1 10000").await?;
    tokio::time::sleep(Duration::from_secs(2)).await;

    let followed = h.follow("e1", 0, Duration::ZERO).await?;

    assert!(
        followed.bytes == lines(10000),
        "{} bytes",
        followed.bytes.len()
    );
    assert_eq!(followed.record.status(), ExecStatus::Exited);
    Ok(())
}

#[tokio::test]
async fn a_signal_and_a_time_limit_end_a_held_command_that_waits() -> Result {
    let mut h = Harness::start_with(retention(4096)).await?;
    h.exec_held("signalled", "exec cat /dev/zero").await?;
    h.client
        .exec(ExecRequest {
            exec_id: "limited".into(),
            argv: vec!["/bin/cat".into(), "/dev/zero".into()],
            hold_output: true,
            process_group: false,
            additional_gids: Vec::new(),
            timeout_seconds: 1,
            ..ExecRequest::default()
        })
        .await?;
    tokio::time::sleep(Duration::from_millis(300)).await;
    h.client
        .signal(SignalRequest {
            exec_id: "signalled".into(),
            signal: 15,
            ..SignalRequest::default()
        })
        .await?;

    for (id, signal) in [("signalled", 15), ("limited", 9)] {
        let followed = h.follow(id, 0, Duration::ZERO).await?;
        assert_eq!(followed.record.term_signal, signal, "{id}");
    }
    Ok(())
}

#[tokio::test]
async fn a_held_command_on_a_terminal_waits_for_its_reader() -> Result {
    let mut h = Harness::start_with(retention(4096)).await?;
    h.client
        .exec(ExecRequest {
            exec_id: "e1".into(),
            argv: vec![SH.into(), "-c".into(), "stty -opost; seq 1 60000".into()],
            hold_output: true,
            process_group: false,
            additional_gids: Vec::new(),
            terminal: Some(TerminalSize {
                rows: 24,
                columns: 80,
            }),
            ..ExecRequest::default()
        })
        .await?;
    tokio::time::sleep(Duration::from_millis(500)).await;

    let followed = h.follow("e1", 0, Duration::ZERO).await?;

    assert!(
        followed.bytes == lines(60000),
        "{} bytes",
        followed.bytes.len()
    );
    Ok(())
}

#[tokio::test]
async fn a_command_still_running_when_the_agent_ends_is_recorded_as_cut_short() -> Result {
    let mut h = Harness::start().await?;
    let started = h.exec("e1", &["/bin/sleep", "30"]).await?;
    assert_eq!(started.status(), ExecStatus::Started);
    let mut stream = h
        .client
        .read_exec_output(ReadExecOutputRequest {
            exec_id: "e1".into(),
            after_offset: 0,
            ..ReadExecOutputRequest::default()
        })
        .await?
        .into_inner();

    if let Some(stop) = h.stop.take() {
        stop.send(()).map_err(|()| "the server was gone")?;
    }
    let (_, record) = tokio::time::timeout(
        std::time::Duration::from_secs(10),
        collect_output(&mut stream),
    )
    .await??;

    assert_eq!(record.status(), ExecStatus::CutShort);
    assert!(!record.reason.is_empty());
    assert_eq!(record.ended_at, None);
    h.server.await??;
    Ok(())
}

#[tokio::test]
async fn write_file_creates_and_replaces_whole_content() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("f");

    h.write(&file, b"first content, in several chunks").await?;
    assert_eq!(std::fs::read(&file)?, b"first content, in several chunks");
    h.write(&file, b"second").await?;
    // The same content again is a success.
    h.write(&file, b"second").await?;

    assert_eq!(std::fs::read(&file)?, b"second");
    assert_eq!(
        std::fs::read_dir(h.dir.path())?.count(),
        1,
        "no temporary file"
    );
    Ok(())
}

#[tokio::test]
async fn a_write_whose_digest_does_not_match_leaves_the_old_content() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("f");
    h.write(&file, b"old").await?;

    let error = h
        .write_parts(&file, b"new, but corrupted in transit", &digest_of(b"new"))
        .await
        .err()
        .ok_or("a corrupted write was accepted")?;

    let status = error.downcast_ref::<tonic::Status>().ok_or("status")?;
    assert_eq!(status.code(), Code::DataLoss);
    assert_eq!(std::fs::read(&file)?, b"old");
    assert_eq!(
        std::fs::read_dir(h.dir.path())?.count(),
        1,
        "no temporary file"
    );
    // Control: the same content with its own digest is committed.
    h.write(&file, b"new, but corrupted in transit").await?;
    assert_eq!(std::fs::read(&file)?, b"new, but corrupted in transit");
    Ok(())
}

#[tokio::test]
async fn a_write_stream_that_ends_before_its_end_message_leaves_the_old_content() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("f");
    h.write(&file, b"old").await?;

    let parts = vec![
        WriteFileRequest {
            part: Some(write_file_request::Part::Start(WriteFileStart {
                container: String::new(),
                path: file.to_str().ok_or("path")?.into(),
                owner: None,
            })),
        },
        WriteFileRequest {
            part: Some(write_file_request::Part::Chunk(b"new".to_vec())),
        },
    ];
    let error = h
        .client
        .write_file(tokio_stream::iter(parts))
        .await
        .err()
        .ok_or("an unfinished write was accepted")?;

    assert_eq!(error.code(), Code::InvalidArgument);
    assert_eq!(std::fs::read(&file)?, b"old");
    assert_eq!(
        std::fs::read_dir(h.dir.path())?.count(),
        1,
        "no temporary file"
    );
    Ok(())
}

/// A numeric field of `/proc/self/status`, such as `Gid:` (real, effective, saved, fs).
fn status_field(name: &str, radix: u32) -> Result<Vec<u32>> {
    let status = std::fs::read_to_string("/proc/self/status")?;
    let line = status
        .lines()
        .find_map(|line| line.strip_prefix(name))
        .ok_or("no such field in /proc/self/status")?;
    Ok(line
        .split_whitespace()
        .filter_map(|n| u32::from_str_radix(n, radix).ok())
        .collect())
}

#[tokio::test]
async fn a_replaced_file_keeps_its_mode_and_group_and_a_new_file_gets_the_default() -> Result {
    use std::os::unix::fs::{MetadataExt, PermissionsExt};
    let mut h = Harness::start().await?;
    let file = h.path("f");
    std::fs::write(&file, b"old")?;
    std::fs::set_permissions(&file, std::fs::Permissions::from_mode(0o640))?;
    // A group other than the primary one, where this process may use one, so a lost group shows.
    let (euid, egid) = (status_field("Uid:", 10)?[1], status_field("Gid:", 10)?[1]);
    let other_gid = status_field("Groups:", 10)?
        .into_iter()
        .find(|gid| *gid != egid)
        .or((euid == 0).then_some(4242));
    if let Some(gid) = other_gid {
        std::os::unix::fs::chown(&file, None, Some(gid))?;
    }
    let before = std::fs::metadata(&file)?;
    assert_eq!(before.mode() & 0o7777, 0o640, "setup: mode");
    assert_eq!(before.gid(), other_gid.unwrap_or(egid), "setup: group");

    h.write(&file, BEFORE).await?;
    assert_eq!(
        h.patch(&file, BEFORE, AFTER, DIFF).await?,
        PatchOutcome::Applied
    );

    let after = std::fs::metadata(&file)?;
    assert_eq!(std::fs::read(&file)?, AFTER);
    assert_eq!(after.mode() & 0o7777, 0o640);
    assert_eq!((after.uid(), after.gid()), (before.uid(), before.gid()));
    // Control: a file that did not exist gets the mode a plain create would give.
    let umask = status_field("Umask:", 8)?[0];
    let fresh = h.path("fresh");
    h.write(&fresh, b"new").await?;
    assert_eq!(std::fs::metadata(&fresh)?.mode() & 0o7777, 0o666 & !umask);
    Ok(())
}

/// This process's effective uid and a group of its other than its effective one, which a write may
/// give a file without privilege, or any group when it runs as root.
fn another_group() -> Result<(u32, u32)> {
    let (euid, egid) = (status_field("Uid:", 10)?[1], status_field("Gid:", 10)?[1]);
    let gid = status_field("Groups:", 10)?
        .into_iter()
        .find(|gid| *gid != egid)
        .or((euid == 0).then_some(4242))
        .ok_or("setup: this process belongs to no group but its effective one, so an owner it gives would not show")?;
    Ok((euid, gid))
}

#[tokio::test]
async fn a_write_and_a_patch_that_name_an_owner_give_the_file_that_owner() -> Result {
    use std::os::unix::fs::MetadataExt;
    let mut h = Harness::start().await?;
    let (uid, gid) = another_group()?;
    let owner = Some(Ids { uid, gid });

    let fresh = h.path("fresh");
    h.write_as(&fresh, BEFORE, &digest_of(BEFORE), owner)
        .await?;
    let created = std::fs::metadata(&fresh)?;
    assert_eq!((created.uid(), created.gid()), (uid, gid), "a created file");

    let replaced = h.path("replaced");
    h.write(&replaced, b"old").await?;
    h.write_as(&replaced, BEFORE, &digest_of(BEFORE), owner)
        .await?;
    let written = std::fs::metadata(&replaced)?;
    assert_eq!(
        (written.uid(), written.gid()),
        (uid, gid),
        "a replaced file"
    );

    let patched = h.path("patched");
    h.write(&patched, BEFORE).await?;
    assert_eq!(
        h.patch_as(&patched, BEFORE, AFTER, DIFF, owner).await?,
        PatchOutcome::Applied
    );
    let after = std::fs::metadata(&patched)?;
    assert_eq!((after.uid(), after.gid()), (uid, gid), "a patched file");

    let made = h.path("made");
    let nested = made.join("inner").join("file");
    h.write_as(&nested, BEFORE, &digest_of(BEFORE), owner)
        .await?;
    for created in [&made, &made.join("inner"), &nested] {
        let created_meta = std::fs::metadata(created)?;
        assert_eq!(
            (created_meta.uid(), created_meta.gid()),
            (uid, gid),
            "{} was created by the write",
            created.display()
        );
    }
    // Control: the directory that was there before keeps its owner.
    let existing = std::fs::metadata(made.parent().ok_or("setup: no parent")?)?;
    assert_ne!(
        existing.gid(),
        gid,
        "the parent of {}, which was there before, keeps its group",
        made.display()
    );
    Ok(())
}

#[tokio::test]
async fn a_write_or_patch_that_names_an_owner_drops_the_old_files_set_id_bits() -> Result {
    use std::os::unix::fs::{MetadataExt, PermissionsExt};
    let mut h = Harness::start().await?;
    let (uid, gid) = another_group()?;
    let owner = Some(Ids { uid, gid });
    let set_id = || std::fs::Permissions::from_mode(0o6755);
    let mode = |path: &Path| std::fs::metadata(path).map(|meta| meta.mode() & 0o7777);

    let written = h.path("written");
    let patched = h.path("patched");
    let unnamed = h.path("unnamed");
    for file in [&written, &patched, &unnamed] {
        h.write(file, BEFORE).await?;
        std::fs::set_permissions(file, set_id())?;
        assert_eq!(mode(file)?, 0o6755, "setup: {}", file.display());
    }

    // Empty content, because writing any clears the bits for a process without CAP_FSETID. The
    // agent is root and has it, and this test need not.
    const EMPTIED: &str = "--- a\n+++ b\n@@ -1,3 +0,0 @@\n-a\n-b\n-c\n";
    h.write_as(&written, b"", &digest_of(b""), owner).await?;
    assert_eq!(mode(&written)?, 0o755, "a write that names an owner");
    assert_eq!(
        h.patch_as(&patched, BEFORE, b"", EMPTIED, owner).await?,
        PatchOutcome::Applied
    );
    assert_eq!(mode(&patched)?, 0o755, "a patch that names an owner");
    // Control: a write that names none keeps the bits with the owner they were set for.
    h.write(&unnamed, b"").await?;
    assert_eq!(mode(&unnamed)?, 0o6755, "a write that names no owner");
    Ok(())
}

#[tokio::test]
async fn an_owner_that_names_the_no_change_id_is_refused_and_writes_nothing() -> Result {
    let mut h = Harness::start().await?;
    let (uid, gid) = another_group()?;
    let file = h.path("f");
    h.write(&file, BEFORE).await?;

    for owner in [Ids { uid: u32::MAX, gid }, Ids { uid, gid: u32::MAX }] {
        let write = h
            .write_as(&file, b"new", &digest_of(b"new"), Some(owner))
            .await
            .err()
            .ok_or("a write naming the no-change id was accepted")?;
        assert_eq!(write.code(), Code::InvalidArgument, "write {owner:?}");
        let patch = h
            .patch_as(&file, BEFORE, AFTER, DIFF, Some(owner))
            .await
            .err()
            .ok_or("a patch naming the no-change id was accepted")?;
        assert_eq!(patch.code(), Code::InvalidArgument, "patch {owner:?}");
        assert_eq!(std::fs::read(&file)?, BEFORE);
    }
    // Control: the same write naming ids this process may give is accepted.
    h.write_as(&file, b"new", &digest_of(b"new"), Some(Ids { uid, gid }))
        .await?;
    assert_eq!(std::fs::read(&file)?, b"new");
    Ok(())
}

const BEFORE: &[u8] = b"a\nb\nc\n";
const AFTER: &[u8] = b"a\nB\nc\n";
const DIFF: &str = "--- a\n+++ b\n@@ -1,3 +1,3 @@\n a\n-b\n+B\n c\n";

#[tokio::test]
async fn patch_applies_when_the_file_is_at_the_base_digest() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("f");
    std::fs::write(&file, BEFORE)?;

    let outcome = h.patch(&file, BEFORE, AFTER, DIFF).await?;

    assert_eq!(outcome, PatchOutcome::Applied);
    assert_eq!(std::fs::read(&file)?, AFTER);
    Ok(())
}

#[tokio::test]
async fn patch_succeeds_without_a_change_when_the_file_is_at_the_expected_digest() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("f");
    std::fs::write(&file, BEFORE)?;
    h.patch(&file, BEFORE, AFTER, DIFF).await?;

    // The retry after an unknown outcome: the diff would not apply to the new content.
    let outcome = h.patch(&file, BEFORE, AFTER, DIFF).await?;

    assert_eq!(outcome, PatchOutcome::AlreadyApplied);
    assert_eq!(std::fs::read(&file)?, AFTER);
    Ok(())
}

#[tokio::test]
async fn patch_fails_and_changes_nothing_when_the_file_is_at_neither_digest() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("f");
    std::fs::write(&file, b"something else\n")?;

    let error = h
        .patch(&file, BEFORE, AFTER, DIFF)
        .await
        .err()
        .ok_or("a patch to an unrelated file was accepted")?;

    assert_eq!(error.code(), Code::FailedPrecondition);
    assert!(error.message().contains("neither"), "{}", error.message());
    assert_eq!(std::fs::read(&file)?, b"something else\n");
    // Control: the same request succeeds once the file is at the base digest.
    std::fs::write(&file, BEFORE)?;
    assert_eq!(
        h.patch(&file, BEFORE, AFTER, DIFF).await?,
        PatchOutcome::Applied
    );
    Ok(())
}

#[tokio::test]
async fn patch_whose_result_is_not_the_expected_digest_changes_nothing() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("f");
    std::fs::write(&file, BEFORE)?;

    let error = h
        .patch(&file, BEFORE, b"not what the patch makes", DIFF)
        .await
        .err()
        .ok_or("a patch with a wrong expectation was accepted")?;

    assert_eq!(error.code(), Code::FailedPrecondition);
    assert_eq!(std::fs::read(&file)?, BEFORE);
    // Control: the same patch with the digest it does produce is applied.
    assert_eq!(
        h.patch(&file, BEFORE, AFTER, DIFF).await?,
        PatchOutcome::Applied
    );
    assert_eq!(std::fs::read(&file)?, AFTER);
    Ok(())
}

#[tokio::test]
async fn two_patches_from_one_base_apply_once_and_the_other_is_refused() -> Result {
    let h = Harness::start().await?;
    let file = h.path("f");
    let other_diff = "--- a\n+++ b\n@@ -1,3 +1,3 @@\n a\n b\n-c\n+C\n";
    let other_after: &[u8] = b"a\nb\nC\n";
    for round in 0..20 {
        std::fs::write(&file, BEFORE)?;
        let (mut first, mut second) = (h.client.clone(), h.client.clone());
        let request = |expected: &[u8], diff: &str| PatchFileRequest {
            container: String::new(),
            path: file.to_str().unwrap_or_default().into(),
            base_digest: digest_of(BEFORE),
            expected_digest: digest_of(expected),
            patch: diff.as_bytes().to_vec(),
            owner: None,
        };
        let (a, b) = tokio::join!(
            first.patch_file(request(AFTER, DIFF)),
            second.patch_file(request(other_after, other_diff))
        );
        let content = std::fs::read(&file)?;
        // Whichever applied is what the file holds, and the other was told it did not.
        match (a, b) {
            (Ok(_), Err(e)) => {
                assert_eq!(e.code(), Code::FailedPrecondition, "round {round}");
                assert_eq!(content, AFTER, "round {round}");
            }
            (Err(e), Ok(_)) => {
                assert_eq!(e.code(), Code::FailedPrecondition, "round {round}");
                assert_eq!(content, other_after, "round {round}");
            }
            (a, b) => {
                return Err(format!("round {round}: {:?} and {:?}", a.is_ok(), b.is_ok()).into());
            }
        }
    }
    Ok(())
}

#[tokio::test]
async fn read_file_returns_the_content_in_chunks() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("big");
    let content: Vec<u8> = (0..200_000u32).map(|i| (i % 251) as u8).collect();
    std::fs::write(&file, &content)?;

    let chunks = h.read(&file).await?;

    assert!(chunks.len() > 1, "{} chunk(s)", chunks.len());
    assert_eq!(chunks.concat(), content);
    Ok(())
}

/// More than what the agent, the connection and the client hold of an answer together, so the agent
/// is still reading when the client has its first chunk.
const LONG: usize = 16 << 20;

/// Opens a read of the file and takes its first chunk, changes the file, and takes the rest. Returns
/// what came and how the stream ended.
async fn read_while(
    h: &mut Harness,
    file: &Path,
    change: impl FnOnce() -> std::io::Result<()>,
) -> std::result::Result<(Vec<u8>, Option<tonic::Status>), Box<dyn std::error::Error>> {
    let mut stream = h
        .client
        .read_file(ReadFileRequest {
            container: String::new(),
            path: file.to_str().ok_or("path")?.into(),
        })
        .await?
        .into_inner();
    let first = stream.message().await?.ok_or("no first chunk")?;
    let mut came = first.chunk;
    change()?;
    loop {
        match stream.message().await {
            Ok(Some(message)) => came.extend(message.chunk),
            Ok(None) => return Ok((came, None)),
            Err(status) => return Ok((came, Some(status))),
        }
    }
}

fn write_at(file: &Path, offset: u64, bytes: &[u8]) -> std::io::Result<()> {
    use std::os::unix::fs::FileExt as _;
    let file = std::fs::OpenOptions::new().write(true).open(file)?;
    file.write_all_at(bytes, offset)
}

#[tokio::test]
async fn read_file_ends_in_an_error_when_the_content_changed_between_two_chunks() -> Result {
    type Change = fn(&Path) -> std::io::Result<()>;
    let changes: [(&str, Change); 4] = [
        ("written in place", |file| write_at(file, 0, b"new")),
        ("with its time put back", |file| {
            let modified = std::fs::metadata(file)?.modified()?;
            write_at(file, 0, b"new")?;
            std::fs::File::open(file)?.set_modified(modified)
        }),
        ("cut short", |file| {
            let file = std::fs::OpenOptions::new().write(true).open(file)?;
            file.set_len(1000)
        }),
        ("written anew and longer", |file| {
            std::fs::write(file, vec![b'n'; LONG + 1000])
        }),
    ];
    let mut h = Harness::start().await?;
    for (name, change) in changes {
        let file = h.path("changing");
        std::fs::write(&file, vec![b'o'; LONG])?;

        let (came, ended) = read_while(&mut h, &file, || change(&file)).await?;

        let status = ended.ok_or(format!("{name}: {} bytes came as a whole file", came.len()))?;
        assert_eq!(status.code(), Code::Aborted, "{name}");
        let changed: FileChanged = details::detail(&status).ok_or("no FileChanged detail")?;
        assert_eq!(changed.path, file.to_str().ok_or("path")?, "{name}");
        // Control: the next read finds the file at rest.
        let now = std::fs::read(&file)?;
        assert!(h.read(&file).await?.concat() == now, "{name}: read again");
    }
    Ok(())
}

#[tokio::test]
async fn read_file_is_whole_when_what_was_read_stays_as_it_was() -> Result {
    use std::io::Read as _;
    use std::os::unix::fs::{MetadataExt as _, PermissionsExt as _};
    type Change = fn(&Path) -> std::io::Result<()>;
    let changes: [(&str, Change); 5] = [
        ("its mode", |file| {
            std::fs::set_permissions(file, std::fs::Permissions::from_mode(0o600))
        }),
        ("its name", |file| {
            std::fs::rename(file, file.with_file_name("moved"))
        }),
        ("another file took its name", |file| {
            let other = file.with_file_name("other");
            std::fs::write(&other, b"another file")?;
            std::fs::rename(&other, file)
        }),
        ("the same bytes were written again", |file| {
            write_at(file, 0, b"ooo")
        }),
        ("the part not read yet", |file| {
            write_at(file, LONG as u64 - 3, b"new")
        }),
    ];
    let mut h = Harness::start().await?;
    for (name, change) in changes {
        let file = h.path("kept");
        std::fs::write(&file, vec![b'o'; LONG])?;
        let mut open = std::fs::File::open(&file)?;
        let before = open.metadata()?;

        let (came, ended) = read_while(&mut h, &file, || change(&file)).await?;

        assert!(ended.is_none(), "{name}: {ended:?}");
        let mut held = Vec::new();
        open.read_to_end(&mut held)?;
        assert!(came == held, "{name}: {} bytes", came.len());
        let after = open.metadata()?;
        assert!(
            (before.ctime(), before.ctime_nsec()) != (after.ctime(), after.ctime_nsec()),
            "{name}: nothing of the file changed"
        );
    }
    Ok(())
}

/// A log is read while it is written to, each time.
#[tokio::test]
async fn read_file_of_a_file_that_only_grows_never_fails() -> Result {
    use std::io::Write as _;
    use std::sync::atomic::{AtomicBool, Ordering};
    let mut h = Harness::start().await?;
    let file = h.path("log");
    std::fs::write(&file, vec![b'o'; 1 << 20])?;
    let done = std::sync::Arc::new(AtomicBool::new(false));
    let writer = {
        let (file, done) = (file.clone(), done.clone());
        std::thread::spawn(move || -> std::io::Result<()> {
            let mut log = std::fs::OpenOptions::new().append(true).open(file)?;
            while !done.load(Ordering::Relaxed) {
                log.write_all(b"n")?;
            }
            Ok(())
        })
    };
    let mut grew = 0;
    let mut reads = Vec::new();
    for _ in 0..50 {
        let before = std::fs::metadata(&file)?.len();
        reads.push(h.read(&file).await.map(|chunks| chunks.concat()));
        grew += usize::from(std::fs::metadata(&file)?.len() > before);
    }
    done.store(true, Ordering::Relaxed);
    writer.join().map_err(|_| "the writer panicked")??;

    assert_eq!(grew, 50, "the file grew during each read");
    for read in reads {
        let read = read?;
        let (old, new) = read.split_at(1 << 20);
        assert!(old.iter().all(|b| *b == b'o') && new.iter().all(|b| *b == b'n'));
    }
    Ok(())
}

/// The node agent finds the ports a guest listens on by reading this table (ADR 0208): a file of
/// `/proc`, whose size reads as zero, under a process's own number, since `/proc/net` is a link.
#[tokio::test]
async fn read_file_returns_the_kernels_table_of_listening_ports() -> Result {
    let mut h = Harness::start().await?;
    let listener = std::net::TcpListener::bind("127.0.0.1:0")?;
    let local = format!("0100007F:{:04X}", listener.local_addr()?.port());

    let table = PathBuf::from(format!("/proc/{}/net/tcp", std::process::id()));
    let table = String::from_utf8(h.read(&table).await?.concat())?;

    let listens = table.lines().any(|line| {
        let fields: Vec<&str> = line.split_whitespace().collect();
        fields.get(1) == Some(&local.as_str()) && fields.get(3) == Some(&"0A")
    });
    assert!(listens, "{local} does not listen in:\n{table}");
    let link = h.read(Path::new("/proc/net/tcp")).await.err();
    assert_eq!(link.ok_or("a link was read")?.code(), Code::InvalidArgument);
    Ok(())
}

#[tokio::test]
async fn read_file_refuses_a_missing_file_a_directory_and_a_relative_path() -> Result {
    let mut h = Harness::start().await?;
    let (missing_path, dir_path) = (h.path("missing"), h.dir.path().to_path_buf());
    let missing = h.read(&missing_path).await.err().ok_or("missing")?;
    let directory = h.read(&dir_path).await.err().ok_or("directory")?;
    let relative = h
        .read(Path::new("relative"))
        .await
        .err()
        .ok_or("relative")?;

    assert_eq!(missing.code(), Code::NotFound);
    assert_eq!(directory.code(), Code::InvalidArgument);
    assert_eq!(relative.code(), Code::InvalidArgument);
    // The directory is a file of the wrong kind; a missing file and a relative path are not.
    let wrong: WrongFileKind = details::detail(&directory).ok_or("no WrongFileKind detail")?;
    assert_eq!(wrong.path, dir_path.to_str().ok_or("path")?);
    assert_eq!(wrong.expected(), EntryKind::File);
    assert_eq!(
        details::detail_types(&directory),
        ["mica.guest.v1alpha1.WrongFileKind"]
    );
    assert!(details::detail_types(&missing).is_empty());
    assert!(details::detail_types(&relative).is_empty());
    // Control: a regular file at an absolute path is read.
    let regular = h.path("regular");
    std::fs::write(&regular, b"content")?;
    assert_eq!(h.read(&regular).await?.concat(), b"content");
    Ok(())
}

#[tokio::test]
async fn a_listing_of_a_regular_file_names_a_directory_as_the_kind_expected() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("regular");
    std::fs::write(&file, b"content")?;

    let listed = h.list(&file).await.err().ok_or("a file was listed")?;

    assert_eq!(listed.code(), Code::InvalidArgument);
    let wrong: WrongFileKind = details::detail(&listed).ok_or("no WrongFileKind detail")?;
    assert_eq!(wrong.path, file.to_str().ok_or("path")?);
    assert_eq!(wrong.expected(), EntryKind::Directory);
    // Control: the directory itself is listed.
    let dir = h.dir.path().to_path_buf();
    assert_eq!(h.list(&dir).await?.concat().len(), 1);
    Ok(())
}

#[tokio::test]
async fn read_file_refuses_a_fifo_promptly_beside_a_regular_file() -> Result {
    let mut h = Harness::start().await?;
    let fifo = h.path("fifo");
    let status = std::process::Command::new("mkfifo").arg(&fifo).status()?;
    assert!(status.success(), "mkfifo");
    let regular = h.path("regular");
    std::fs::write(&regular, b"content")?;

    let refused = tokio::time::timeout(std::time::Duration::from_secs(2), h.read(&fifo))
        .await?
        .err()
        .ok_or("a FIFO was read")?;

    assert_eq!(refused.code(), Code::InvalidArgument);
    assert_eq!(h.read(&regular).await?.concat(), b"content");
    Ok(())
}

/// The status a write that must be refused answers with.
async fn refused_write(h: &mut Harness, path: &Path) -> Result<tonic::Status> {
    let error = h
        .write(path, b"redirected")
        .await
        .err()
        .ok_or_else(|| format!("a write to {} was accepted", path.display()))?;
    Ok(error
        .downcast_ref::<tonic::Status>()
        .ok_or("not a status")?
        .clone())
}

/// The kind a refusal's `WrongFileKind` detail says the call needed.
fn expected_kind(status: &tonic::Status) -> Result<EntryKind> {
    let wrong: WrongFileKind = details::detail(status).ok_or("no WrongFileKind detail")?;
    Ok(wrong.expected())
}

/// Every entry under `dir`, as paths relative to it, sorted.
fn tree(dir: &Path) -> Result<Vec<PathBuf>> {
    let mut found = Vec::new();
    let mut pending = vec![dir.to_path_buf()];
    while let Some(next) = pending.pop() {
        for entry in std::fs::read_dir(&next)? {
            let entry = entry?;
            if entry.file_type()?.is_dir() {
                pending.push(entry.path());
            }
            found.push(entry.path().strip_prefix(dir)?.to_path_buf());
        }
    }
    found.sort();
    Ok(found)
}

#[tokio::test]
async fn a_write_replaces_a_link_at_the_final_component_and_leaves_its_target() -> Result {
    let mut h = Harness::start().await?;
    let real = h.path("real");
    let link = h.path("link");
    std::fs::write(&real, BEFORE)?;
    std::os::unix::fs::symlink(&real, &link)?;
    assert!(std::fs::symlink_metadata(&link)?.is_symlink());

    h.write(&link, b"written at the link").await?;

    assert!(
        std::fs::symlink_metadata(&link)?.is_file(),
        "the link is now a regular file"
    );
    assert_eq!(std::fs::read(&link)?, b"written at the link");
    assert_eq!(
        std::fs::read(&real)?,
        BEFORE,
        "the link's target is untouched"
    );
    // Control: a write to the target itself replaces it.
    h.write(&real, b"written at the target").await?;
    assert_eq!(std::fs::read(&real)?, b"written at the target");
    Ok(())
}

#[tokio::test]
async fn a_read_refuses_a_link_at_the_final_component() -> Result {
    let mut h = Harness::start().await?;
    let real = h.path("real");
    let link = h.path("link");
    let dangling = h.path("dangling");
    std::fs::write(&real, BEFORE)?;
    std::os::unix::fs::symlink(&real, &link)?;
    std::os::unix::fs::symlink(h.path("missing"), &dangling)?;
    for planted in [&link, &dangling] {
        assert!(std::fs::symlink_metadata(planted)?.is_symlink());
    }

    for linked in [&link, &dangling] {
        let refused = h
            .read(linked)
            .await
            .err()
            .ok_or("a read through a link was accepted")?;
        assert_eq!(refused.code(), Code::InvalidArgument);
        assert_eq!(expected_kind(&refused)?, EntryKind::File);
    }
    // Control: the same read of the target itself is served.
    assert_eq!(h.read(&real).await?.concat(), BEFORE);
    Ok(())
}

#[tokio::test]
async fn a_read_refuses_a_link_at_an_inner_component() -> Result {
    let mut h = Harness::start().await?;
    let outside = tempfile::tempdir()?;
    std::fs::write(outside.path().join("f"), BEFORE)?;
    let inner = h.path("inner");
    std::os::unix::fs::symlink(outside.path(), &inner)?;
    // A relative link to a directory beside it, which stays beneath the root, the same.
    std::fs::create_dir(h.path("sibling"))?;
    std::fs::write(h.path("sibling/f"), BEFORE)?;
    let relative = h.path("relative");
    std::os::unix::fs::symlink("sibling", &relative)?;
    // A link below a real directory, and a file where the path needs a directory.
    std::fs::create_dir(h.path("real"))?;
    std::os::unix::fs::symlink(outside.path(), h.path("real/deep"))?;
    std::fs::write(h.path("plain"), BEFORE)?;
    for planted in [&inner, &relative, &h.path("real/deep")] {
        assert!(std::fs::symlink_metadata(planted)?.is_symlink());
    }

    for through in [
        inner.join("f"),
        relative.join("f"),
        h.path("real/deep/f"),
        inner.join("missing/f"),
    ] {
        let refused = h
            .read(&through)
            .await
            .err()
            .ok_or("a read through a link was accepted")?;
        assert_eq!(refused.code(), Code::InvalidArgument, "{through:?}");
        assert_eq!(
            expected_kind(&refused)?,
            EntryKind::Directory,
            "{through:?}"
        );
    }
    let plain = h
        .read(&h.path("plain/f"))
        .await
        .err()
        .ok_or("a read below a file was accepted")?;
    assert_eq!(expected_kind(&plain)?, EntryKind::Directory);
    // Control: the same read by the directory's own path is served.
    assert_eq!(h.read(&outside.path().join("f")).await?.concat(), BEFORE);
    Ok(())
}

#[tokio::test]
async fn a_read_refuses_a_path_with_a_parent_component_or_naming_only_the_root() -> Result {
    let mut h = Harness::start().await?;
    std::fs::create_dir(h.path("d"))?;
    std::fs::write(h.path("f"), BEFORE)?;
    // The agent's refusal of these carries no detail: the daemon refuses them first (ADR 0103).
    for refused in [h.path("d/../f"), PathBuf::from("/")] {
        let status = h
            .read(&refused)
            .await
            .err()
            .ok_or("an unclean path was accepted")?;
        assert_eq!(status.code(), Code::InvalidArgument, "{refused:?}");
    }
    Ok(())
}

#[tokio::test]
async fn a_patch_refuses_a_link_at_the_final_component() -> Result {
    let mut h = Harness::start().await?;
    let real = h.path("real");
    let link = h.path("link");
    std::fs::write(&real, BEFORE)?;
    std::os::unix::fs::symlink(&real, &link)?;

    let refused = h
        .patch(&link, BEFORE, AFTER, DIFF)
        .await
        .err()
        .ok_or("a patch through a link was accepted")?;

    assert_eq!(refused.code(), Code::InvalidArgument);
    assert_eq!(expected_kind(&refused)?, EntryKind::File);
    assert_eq!(std::fs::read(&real)?, BEFORE);
    assert!(std::fs::symlink_metadata(&link)?.is_symlink());
    // Control: the same patch to the target applies.
    assert_eq!(
        h.patch(&real, BEFORE, AFTER, DIFF).await?,
        PatchOutcome::Applied
    );
    Ok(())
}

#[tokio::test]
async fn a_write_and_a_patch_through_a_link_at_an_inner_component_write_nothing() -> Result {
    let mut h = Harness::start().await?;
    let outside = tempfile::tempdir()?;
    std::fs::write(outside.path().join("f"), BEFORE)?;
    let inner = h.path("inner");
    std::os::unix::fs::symlink(outside.path(), &inner)?;
    assert!(std::fs::symlink_metadata(&inner)?.is_symlink());

    let written = refused_write(&mut h, &inner.join("f")).await?;
    assert_eq!(written.code(), Code::InvalidArgument);
    assert_eq!(expected_kind(&written)?, EntryKind::Directory);
    let patched = h
        .patch(&inner.join("f"), BEFORE, AFTER, DIFF)
        .await
        .err()
        .ok_or("a patch through a link was accepted")?;
    assert_eq!(patched.code(), Code::InvalidArgument);
    assert_eq!(expected_kind(&patched)?, EntryKind::Directory);
    // A link deeper in the path, and one whose directories below it are missing, the same.
    let deeper = refused_write(&mut h, &inner.join("new/f")).await?;
    assert_eq!(expected_kind(&deeper)?, EntryKind::Directory);
    // A relative link to a directory beside it, which stays beneath the root, the same.
    std::fs::create_dir(h.path("sibling"))?;
    let relative = h.path("relative");
    std::os::unix::fs::symlink("sibling", &relative)?;
    let beside = refused_write(&mut h, &relative.join("f")).await?;
    assert_eq!(expected_kind(&beside)?, EntryKind::Directory);

    assert_eq!(std::fs::read(outside.path().join("f"))?, BEFORE);
    assert_eq!(
        tree(outside.path())?,
        vec![PathBuf::from("f")],
        "nothing written"
    );
    assert_eq!(
        tree(h.dir.path())?,
        ["inner", "relative", "sibling"].map(PathBuf::from).to_vec()
    );
    // Control: the same write to the directory the link names is accepted.
    h.write(&outside.path().join("f"), b"direct").await?;
    assert_eq!(std::fs::read(outside.path().join("f"))?, b"direct");
    Ok(())
}

#[tokio::test]
async fn a_write_creates_the_missing_directories_of_its_path() -> Result {
    use std::os::unix::fs::{MetadataExt, PermissionsExt};
    let mut h = Harness::start().await?;
    // A set-group-ID parent would give a new directory its group and its set-group-ID bit.
    let parent = h.path("parent");
    std::fs::create_dir(&parent)?;
    std::fs::set_permissions(&parent, std::fs::Permissions::from_mode(0o2775))?;
    assert_eq!(std::fs::metadata(&parent)?.mode() & 0o7777, 0o2775);
    let file = parent.join("a/b/c/token");

    h.write(&file, b"deep").await?;

    assert_eq!(std::fs::read(&file)?, b"deep");
    let (uid, gid) = (nix::unistd::geteuid(), nix::unistd::getegid());
    for dir in ["a", "a/b", "a/b/c"] {
        let metadata = std::fs::symlink_metadata(parent.join(dir))?;
        assert!(metadata.is_dir(), "{dir}");
        assert_eq!(metadata.mode() & 0o7777, 0o700, "{dir}");
        assert_eq!(
            (metadata.uid(), metadata.gid()),
            (uid.as_raw(), gid.as_raw()),
            "{dir}"
        );
    }
    assert_eq!(
        tree(&parent)?,
        ["a", "a/b", "a/b/c", "a/b/c/token"]
            .map(PathBuf::from)
            .to_vec(),
        "no temporary file"
    );
    // Control: a patch creates no directory, and answers that the path names nothing.
    let missing = h
        .patch(&h.path("other/f"), BEFORE, AFTER, DIFF)
        .await
        .err()
        .ok_or("a patch of a missing path was accepted")?;
    assert_eq!(missing.code(), Code::NotFound);
    assert!(!h.path("other").exists());
    Ok(())
}

#[tokio::test]
async fn a_write_refuses_a_link_where_a_directory_is_missing() -> Result {
    let mut h = Harness::start().await?;
    let elsewhere = tempfile::tempdir()?;
    let dangling = h.path("dangling");
    std::os::unix::fs::symlink(elsewhere.path().join("made"), &dangling)?;
    assert!(std::fs::symlink_metadata(&dangling)?.is_symlink());

    let refused = refused_write(&mut h, &dangling.join("x/f")).await?;

    assert_eq!(refused.code(), Code::InvalidArgument);
    assert_eq!(expected_kind(&refused)?, EntryKind::Directory);
    assert!(
        !elsewhere.path().join("made").exists(),
        "no directory made where the link points"
    );
    assert_eq!(tree(h.dir.path())?, vec![PathBuf::from("dangling")]);
    // Control: the same path with a real directory missing there is created.
    std::fs::remove_file(&dangling)?;
    h.write(&dangling.join("x/f"), b"made").await?;
    assert_eq!(std::fs::read(dangling.join("x/f"))?, b"made");
    Ok(())
}

#[tokio::test]
async fn a_write_refuses_a_file_where_its_path_needs_a_directory() -> Result {
    let mut h = Harness::start().await?;
    let plain = h.path("plain");
    std::fs::write(&plain, b"kept")?;

    let refused = refused_write(&mut h, &plain.join("sub/f")).await?;

    assert_eq!(refused.code(), Code::InvalidArgument);
    assert_eq!(expected_kind(&refused)?, EntryKind::Directory);
    assert_eq!(std::fs::read(&plain)?, b"kept");
    assert_eq!(tree(h.dir.path())?, vec![PathBuf::from("plain")]);
    // Control: the same path under a directory is written.
    std::fs::remove_file(&plain)?;
    std::fs::create_dir(&plain)?;
    h.write(&plain.join("sub/f"), b"new").await?;
    assert_eq!(std::fs::read(plain.join("sub/f"))?, b"new");
    Ok(())
}

#[tokio::test]
async fn a_write_replaces_a_dangling_link_at_the_final_component() -> Result {
    let mut h = Harness::start().await?;
    let target = h.path("absent");
    let link = h.path("dangling");
    std::os::unix::fs::symlink(&target, &link)?;

    h.write(&link, b"written at the link").await?;

    assert!(
        std::fs::symlink_metadata(&link)?.is_file(),
        "the link is now a regular file"
    );
    assert_eq!(std::fs::read(&link)?, b"written at the link");
    assert!(
        std::fs::symlink_metadata(&target).is_err(),
        "the link's target was not created"
    );
    Ok(())
}

#[tokio::test]
async fn a_write_and_a_patch_refuse_a_path_with_a_parent_component() -> Result {
    let mut h = Harness::start().await?;
    std::fs::create_dir(h.path("d"))?;
    let file = h.path("f");
    std::fs::write(&file, BEFORE)?;
    let up = h.path("d/../f");

    let refused = refused_write(&mut h, &up).await?;
    assert_eq!(refused.code(), Code::InvalidArgument);
    let refused = h
        .patch(&up, BEFORE, AFTER, DIFF)
        .await
        .err()
        .ok_or("a patch through .. was accepted")?;
    assert_eq!(refused.code(), Code::InvalidArgument);
    assert_eq!(std::fs::read(&file)?, BEFORE, "nothing written");

    // Control: the same file named without `..` is written.
    h.write(&file, b"written").await?;
    assert_eq!(std::fs::read(&file)?, b"written");
    Ok(())
}

#[tokio::test]
async fn write_and_patch_refuse_a_target_that_is_not_a_regular_file() -> Result {
    let mut h = Harness::start().await?;
    let directory = h.path("directory");
    std::fs::create_dir(&directory)?;
    std::fs::write(directory.join("inside"), b"kept")?;
    let fifo = h.path("fifo");
    let status = std::process::Command::new("mkfifo").arg(&fifo).status()?;
    assert!(status.success(), "mkfifo");
    let to_directory = h.path("to-directory");
    std::os::unix::fs::symlink(&directory, &to_directory)?;

    let limit = std::time::Duration::from_secs(2);
    for target in [&directory, &fifo] {
        let written = tokio::time::timeout(limit, h.write(target, b"new"))
            .await?
            .err()
            .ok_or("a write was accepted")?;
        assert_eq!(
            code(&*written),
            Some(Code::InvalidArgument),
            "{}",
            target.display()
        );
    }
    // A link to a directory is a link, which a patch refuses and a write would replace.
    for target in [&directory, &fifo, &to_directory] {
        let patched = tokio::time::timeout(limit, h.patch(target, BEFORE, AFTER, DIFF))
            .await?
            .err()
            .ok_or("a patch was accepted")?;
        assert_eq!(
            patched.code(),
            Code::InvalidArgument,
            "{}",
            target.display()
        );
        let wrong: WrongFileKind = details::detail(&patched).ok_or("no WrongFileKind detail")?;
        assert_eq!(wrong.expected(), EntryKind::File, "{}", target.display());
    }

    assert_eq!(std::fs::read(directory.join("inside"))?, b"kept");
    assert_eq!(
        std::fs::read_dir(&directory)?.count(),
        1,
        "no temporary file in the directory"
    );
    assert_eq!(
        std::fs::read_dir(h.dir.path())?.count(),
        3,
        "no temporary file beside the targets"
    );
    // Control: a regular file in the same directory is written.
    h.write(&h.path("regular"), b"new").await?;
    assert_eq!(std::fs::read(h.path("regular"))?, b"new");
    Ok(())
}

#[tokio::test]
async fn list_files_names_each_entry_with_its_kind_and_size() -> Result {
    let mut h = Harness::start().await?;
    std::fs::write(h.path("file"), b"12345")?;
    std::fs::create_dir(h.path("dir"))?;
    std::os::unix::fs::symlink("file", h.path("link"))?;

    let dir_path = h.dir.path().to_path_buf();
    let listed = h.list(&dir_path).await?.concat();

    let summary: Vec<_> = listed
        .iter()
        .map(|e| (e.path.clone(), e.kind(), e.size))
        .collect();
    let dir = h.dir.path().display();
    assert_eq!(
        summary,
        vec![
            (format!("{dir}/dir"), EntryKind::Directory, summary[0].2),
            (format!("{dir}/file"), EntryKind::File, 5),
            (format!("{dir}/link"), EntryKind::Symlink, summary[2].2),
        ]
    );
    Ok(())
}

#[tokio::test]
async fn a_listing_and_a_search_larger_than_one_message_arrive_sorted_across_messages() -> Result {
    let mut h = Harness::start().await?;
    for n in 0..1100 {
        std::fs::write(h.path(&format!("f{n:04}")), b"")?;
    }
    let dir = h.dir.path().to_path_buf();

    let runs = h.list(&dir).await?;
    let found = h.search(&dir, "f*").await?;

    assert!(runs.len() > 1, "{} message(s)", runs.len());
    let listed: Vec<String> = runs.concat().into_iter().map(|e| e.path).collect();
    assert_eq!(listed.len(), 1100);
    assert!(listed.is_sorted());
    assert_eq!(
        found.into_iter().map(|e| e.path).collect::<Vec<_>>(),
        listed
    );
    // Control: a directory with few entries is one message.
    let small = h.path("small");
    std::fs::create_dir(&small)?;
    std::fs::write(small.join("only"), b"")?;
    assert_eq!(h.list(&small).await?.len(), 1);
    Ok(())
}

#[tokio::test]
async fn a_request_over_the_size_limit_is_refused_and_one_under_it_is_served() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("f");
    std::fs::write(&file, BEFORE)?;
    let patch_of = |size: usize| PatchFileRequest {
        container: String::new(),
        path: file.to_str().unwrap_or_default().into(),
        base_digest: digest_of(BEFORE),
        expected_digest: digest_of(AFTER),
        patch: vec![b'x'; size],
        owner: None,
    };

    let over = h
        .client
        .patch_file(patch_of(17 * 1024 * 1024))
        .await
        .err()
        .ok_or("an oversized request was accepted")?;
    let under = h
        .client
        // Above tonic's own 4 MiB default, so only the explicit limit lets it through.
        .patch_file(patch_of(5 * 1024 * 1024))
        .await
        .err()
        .ok_or("a junk patch was applied")?;

    assert_eq!(over.code(), Code::OutOfRange, "{}", over.message());
    // The size limit is tonic's own OUT_OF_RANGE, which is not an output read: no detail.
    assert!(details::detail_types(&over).is_empty());
    // The smaller one reached the service, which refused the patch itself.
    assert!(
        matches!(
            under.code(),
            Code::InvalidArgument | Code::FailedPrecondition
        ),
        "{under:?}"
    );
    assert_eq!(std::fs::read(&file)?, BEFORE);
    Ok(())
}

#[tokio::test]
async fn search_files_matches_a_glob_against_paths_below_the_directory() -> Result {
    let mut h = Harness::start().await?;
    std::fs::create_dir_all(h.path("a/b"))?;
    std::fs::write(h.path("a/x.txt"), b"")?;
    std::fs::write(h.path("a/b/y.txt"), b"")?;
    std::fs::write(h.path("z.rs"), b"")?;
    std::fs::write(h.path("top.txt"), b"")?;
    let root: String = h.dir.path().to_str().ok_or("dir")?.into();
    let dir = h.dir.path().to_path_buf();

    let mut search = async |pattern: &str| -> Result<Vec<String>> {
        let matches = h.search(&dir, pattern).await?;
        Ok(matches
            .into_iter()
            .map(|m| m.path.replacen(&root, "", 1))
            .collect())
    };

    assert_eq!(
        search("**/*.txt").await?,
        ["/a/b/y.txt", "/a/x.txt", "/top.txt"]
    );
    // "*" does not cross a directory boundary, so only the top level matches.
    assert_eq!(search("*.txt").await?, ["/top.txt"]);
    assert_eq!(search("*.md").await?, Vec::<String>::new());
    let invalid = search("[")
        .await
        .err()
        .ok_or("an invalid glob was accepted")?;
    let status = invalid.downcast_ref::<tonic::Status>().ok_or("status")?;
    assert_eq!(status.code(), Code::InvalidArgument);
    Ok(())
}

#[tokio::test]
async fn health_answers_and_hello_names_the_version_the_contracts_and_the_common_features() -> Result
{
    let mut h = Harness::start().await?;

    h.client.health(HealthRequest {}).await?;
    let hello = h
        .client
        .hello(HelloRequest {
            client_version: "0.0.0-test".into(),
            features: vec![
                "remove-file/v1".into(),
                "plugins/v1".into(),
                "display/v1".into(),
                "terminal/v1".into(),
            ],
        })
        .await?
        .into_inner();

    assert_eq!(hello.agent_version, env!("CARGO_PKG_VERSION"));
    assert_eq!(hello.api_versions, ["v1alpha1"]);
    // Only what both serve, in the agent's order: the agent does not serve display/v1.
    assert_eq!(
        hello.features,
        ["terminal/v1", "plugins/v1", "remove-file/v1"]
    );
    Ok(())
}

#[tokio::test]
async fn hello_to_a_client_that_serves_no_feature_of_the_agent_lists_none() -> Result {
    let mut h = Harness::start().await?;

    let hello = h
        .client
        .hello(HelloRequest {
            client_version: "0.0.0-old".into(),
            features: vec!["terminal/v2".into()],
        })
        .await?
        .into_inner();

    assert!(hello.features.is_empty(), "{:?}", hello.features);
    assert_eq!(hello.api_versions, ["v1alpha1"]);
    Ok(())
}

async fn start_on_terminal(
    h: &mut Harness,
    id: &str,
    script: &str,
    rows: u32,
    columns: u32,
) -> Result {
    h.client
        .exec(ExecRequest {
            exec_id: id.into(),
            argv: vec![SH.into(), "-c".into(), script.into()],
            terminal: Some(TerminalSize { rows, columns }),
            ..ExecRequest::default()
        })
        .await?;
    Ok(())
}

async fn resize(
    h: &mut Harness,
    id: &str,
    rows: u32,
    columns: u32,
) -> std::result::Result<(), tonic::Status> {
    h.client
        .resize_terminal(ResizeTerminalRequest {
            container: String::new(),
            exec_id: id.into(),
            size: Some(TerminalSize { rows, columns }),
        })
        .await?;
    Ok(())
}

/// Read the stream until its output so far contains `text`, and return that output.
async fn read_until(stream: &mut Streaming<ReadExecOutputResponse>, text: &str) -> Result<String> {
    let mut seen = Vec::new();
    while !String::from_utf8_lossy(&seen).contains(text) {
        match stream.message().await?.ok_or("the stream ended")?.part {
            Some(read_exec_output_response::Part::Chunk(chunk)) => {
                assert_eq!(
                    chunk.stream(),
                    OutputStream::Stdout,
                    "a terminal's output is stdout"
                );
                seen.extend(chunk.data);
            }
            _ => {
                return Err(format!(
                    "the command ended before {text:?}: {:?}",
                    String::from_utf8_lossy(&seen)
                )
                .into());
            }
        }
    }
    Ok(String::from_utf8_lossy(&seen).into_owned())
}

#[tokio::test]
async fn a_command_on_a_terminal_reads_its_size_takes_input_and_sees_a_resize() -> Result {
    let mut h = Harness::start().await?;
    start_on_terminal(
        &mut h,
        "t1",
        "[ -t 0 ] && [ -t 1 ] && echo on-a-terminal; stty size; read line; stty size; echo got-$line",
        24,
        80,
    )
    .await?;
    let mut stream = h.output_from_the_start("t1").await?;
    let first = read_until(&mut stream, "24 80").await?;
    assert!(first.contains("on-a-terminal"), "{first:?}");

    resize(&mut h, "t1", 40, 100).await?;
    let taken = write_input(&mut h, "t1", 0, b"hello\n", false).await?;
    assert_eq!(taken.accepted_offset, 6);

    let (chunks, record) = collect_output(&mut stream).await?;
    let rest = String::from_utf8_lossy(&stream_bytes(&chunks, OutputStream::Stdout)).into_owned();
    assert!(rest.contains("40 100"), "{rest:?}");
    assert!(rest.contains("got-hello"), "{rest:?}");
    assert!(stream_bytes(&chunks, OutputStream::Stderr).is_empty());
    assert_eq!(record.status(), ExecStatus::Exited);
    assert_eq!(record.exit_code, 0);
    Ok(())
}

#[tokio::test]
async fn a_terminal_session_ends_with_its_command_and_then_takes_no_resize_or_input() -> Result {
    let mut h = Harness::start().await?;
    start_on_terminal(&mut h, "t1", "echo ready; sleep 30", 24, 80).await?;
    let mut stream = h.output_from_the_start("t1").await?;
    read_until(&mut stream, "ready").await?;

    // The terminal's hangup ends the shell, as closing a terminal window does.
    h.client
        .signal(SignalRequest {
            container: String::new(),
            exec_id: "t1".into(),
            signal: 1,
        })
        .await?;
    let (_, record) = collect_output(&mut stream).await?;
    assert_eq!(record.status(), ExecStatus::Exited);
    assert_eq!(record.term_signal, 1);

    let late = resize(&mut h, "t1", 30, 90)
        .await
        .err()
        .ok_or("a resize of an ended terminal was accepted")?;
    assert_eq!(late.code(), Code::FailedPrecondition);
    let input = write_input(&mut h, "t1", 0, b"x", false)
        .await
        .err()
        .ok_or("input to an ended terminal was accepted")?;
    assert_eq!(input.code(), Code::FailedPrecondition);
    Ok(())
}

#[tokio::test]
async fn a_resize_needs_a_running_terminal_exec_and_a_size_of_one_to_65535() -> Result {
    let mut h = Harness::start().await?;
    start_with_input(&mut h, "piped", &["/bin/cat"], 0).await?;
    start_on_terminal(&mut h, "t1", "sleep 30", 24, 80).await?;

    let piped = resize(&mut h, "piped", 24, 80)
        .await
        .err()
        .ok_or("a resize of an exec with no terminal was accepted")?;
    assert_eq!(piped.code(), Code::FailedPrecondition);
    let unknown = resize(&mut h, "absent", 24, 80)
        .await
        .err()
        .ok_or("a resize of an unknown exec was accepted")?;
    assert_eq!(unknown.code(), Code::NotFound);
    for (rows, columns) in [(0, 80), (24, 65536)] {
        let wrong = resize(&mut h, "t1", rows, columns)
            .await
            .err()
            .ok_or("a resize to a size out of range was accepted")?;
        assert_eq!(wrong.code(), Code::InvalidArgument);
    }
    let start = h
        .client
        .exec(ExecRequest {
            exec_id: "t2".into(),
            argv: vec!["/bin/true".into()],
            terminal: Some(TerminalSize {
                rows: 0,
                columns: 80,
            }),
            ..ExecRequest::default()
        })
        .await
        .err()
        .ok_or("a terminal with no rows was started")?;
    assert_eq!(start.code(), Code::InvalidArgument);
    // The control: a size in range is taken.
    resize(&mut h, "t1", 1, 65535).await?;
    Ok(())
}

#[tokio::test]
async fn a_remove_takes_a_file_a_link_and_an_empty_directory_and_not_a_links_target() -> Result {
    let mut h = Harness::start().await?;
    let real = h.path("real");
    let link = h.path("link");
    let empty = h.path("empty");
    let file = h.path("file");
    std::fs::write(&real, BEFORE)?;
    std::fs::write(&file, BEFORE)?;
    std::os::unix::fs::symlink(&real, &link)?;
    std::fs::create_dir(&empty)?;
    assert_eq!(
        tree(h.dir.path())?,
        ["empty", "file", "link", "real"]
            .map(PathBuf::from)
            .to_vec()
    );

    h.remove(&file).await?;
    h.remove(&link).await?;
    h.remove(&empty).await?;

    assert_eq!(
        tree(h.dir.path())?,
        vec![PathBuf::from("real")],
        "the file, the link and the empty directory are gone"
    );
    assert_eq!(
        std::fs::read(&real)?,
        BEFORE,
        "the link's target is untouched"
    );
    Ok(())
}

#[tokio::test]
async fn a_remove_of_a_path_that_names_nothing_is_not_found_and_a_repeat_the_same() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("file");
    std::fs::write(&file, BEFORE)?;
    h.remove(&file).await?;

    let again = h
        .remove(&file)
        .await
        .err()
        .ok_or("a second remove succeeded")?;
    assert_eq!(again.code(), Code::NotFound);
    let deeper = h
        .remove(&h.path("missing/file"))
        .await
        .err()
        .ok_or("a remove under a missing directory succeeded")?;
    assert_eq!(deeper.code(), Code::NotFound);
    Ok(())
}

#[tokio::test]
async fn a_remove_refuses_a_directory_that_is_not_empty_and_removes_nothing() -> Result {
    let mut h = Harness::start().await?;
    let dir = h.path("dir");
    std::fs::create_dir(&dir)?;
    std::fs::write(dir.join("f"), BEFORE)?;

    let refused = h
        .remove(&dir)
        .await
        .err()
        .ok_or("a directory that is not empty was removed")?;
    assert_eq!(refused.code(), Code::FailedPrecondition);
    assert_eq!(
        tree(h.dir.path())?,
        ["dir", "dir/f"].map(PathBuf::from).to_vec()
    );
    // Control: once it is empty the same remove takes it.
    h.remove(&dir.join("f")).await?;
    h.remove(&dir).await?;
    assert!(tree(h.dir.path())?.is_empty());
    Ok(())
}

#[tokio::test]
async fn a_remove_through_a_link_at_an_inner_component_removes_nothing() -> Result {
    let mut h = Harness::start().await?;
    let outside = tempfile::tempdir()?;
    std::fs::write(outside.path().join("f"), BEFORE)?;
    let inner = h.path("inner");
    std::os::unix::fs::symlink(outside.path(), &inner)?;
    assert!(std::fs::symlink_metadata(&inner)?.is_symlink());

    let refused = h
        .remove(&inner.join("f"))
        .await
        .err()
        .ok_or("a remove through a link was accepted")?;
    assert_eq!(refused.code(), Code::InvalidArgument);
    assert_eq!(expected_kind(&refused)?, EntryKind::Directory);
    let named = h
        .remove(&h.path("file/f"))
        .await
        .err()
        .ok_or("a remove under a regular file was accepted")?;
    assert_eq!(
        named.code(),
        Code::NotFound,
        "no file is there to be a component"
    );
    std::fs::write(h.path("file"), BEFORE)?;
    let under_file = h
        .remove(&h.path("file/f"))
        .await
        .err()
        .ok_or("a remove under a regular file was accepted")?;
    assert_eq!(expected_kind(&under_file)?, EntryKind::Directory);

    assert_eq!(std::fs::read(outside.path().join("f"))?, BEFORE);
    // Control: the same remove at the directory the link names is accepted.
    h.remove(&outside.path().join("f")).await?;
    assert!(tree(outside.path())?.is_empty());
    Ok(())
}

#[tokio::test]
async fn a_remove_refuses_a_path_with_a_parent_component_or_naming_only_the_root() -> Result {
    let mut h = Harness::start().await?;
    let file = h.path("file");
    std::fs::write(&file, BEFORE)?;
    for path in [
        h.dir
            .path()
            .join("..")
            .join(h.dir.path().file_name().ok_or("no name")?)
            .join("file"),
        PathBuf::from("/"),
        PathBuf::from("relative"),
    ] {
        let refused = h
            .remove(&path)
            .await
            .err()
            .ok_or_else(|| format!("{} was accepted", path.display()))?;
        assert_eq!(refused.code(), Code::InvalidArgument, "{}", path.display());
    }
    assert_eq!(std::fs::read(&file)?, BEFORE);
    Ok(())
}
