//! The connection to the computer's sound server, by the PulseAudio protocol that PipeWire speaks on
//! the socket `PULSE_SERVER` names.

use std::collections::VecDeque;
use std::convert::Infallible;
use std::ffi::CStr;
use std::fmt::Display;
use std::io::{self, BufReader, Read, Write};
use std::os::unix::net::UnixStream;
use std::sync::mpsc::{Receiver, SyncSender, sync_channel};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::thread;
use std::time::Duration;

use pulseaudio::protocol::stream::{BufferAttr, StreamFlags};
use pulseaudio::protocol::{
    AuthParams, AuthReply, ChannelMap, Command, CreatePlaybackStreamReply, CreateRecordStreamReply,
    DESCRIPTOR_SIZE, Descriptor, DescriptorFlags, MAX_VERSION, PlaybackStreamParams, Prop, Props,
    ProtocolError, RecordStreamParams, SampleFormat, SampleSpec, SetClientNameReply,
    encode_descriptor, read_ack_message, read_descriptor, read_reply_message,
    write_command_message,
};

use crate::device::{Lost, connect};
use crate::host::Input;

/// The samples of one channel in a second, in every stream.
pub const RATE: u32 = 48_000;
/// The bytes of a sample of one channel: signed 16-bit little-endian.
pub const SAMPLE: usize = 2;

/// How long the server may take to do what it is asked.
const ANSWER: Duration = Duration::from_millis(500);
/// The channel of a packet that is no sound.
const CONTROL: u32 = u32::MAX;
/// The bytes of the secret a client shows. PipeWire takes any, and asks for this many.
const COOKIE: usize = 256;
/// Longer than any packet of the server.
const LONGEST: u32 = 4 << 20;

/// How much of what is to be played the server has at a time: 100 ms, so that it goes on while this
/// program waits for a processor.
const AHEAD: u32 = RATE / 10;
/// How much the server asks for at a time, and takes at a time as a rule.
const PLAYED_AT_ONCE: u32 = 256;
/// The most the server takes at a time.
const MOST_AT_ONCE: usize = 1024;

/// The sound server, for the driver's thread.
pub struct Server {
    to: Arc<Mutex<UnixStream>>,
    playing: Arc<Mutex<Option<Playing>>>,
    version: u16,
    asked: u32,
    answers: Receiver<Answer>,
}

/// The number of a question and the server's reply to it.
type Answer = (u32, Vec<u8>);

/// The stream that plays, of one channel.
struct Playing {
    stream: u32,
    /// The bytes the server has not been given.
    waiting: VecDeque<u8>,
    /// How many bytes more the server takes now.
    wanted: usize,
    /// The bytes the server asked for since the start.
    asked: u64,
    /// How many bytes it asks for ahead of what it plays.
    ahead: u64,
}

impl Playing {
    /// Gives the server what it takes.
    fn give(&mut self, to: &Mutex<UnixStream>) -> io::Result<()> {
        let length = self.wanted.min(self.waiting.len());
        if length == 0 {
            return Ok(());
        }
        let mut packet = vec![0; DESCRIPTOR_SIZE];
        packet.extend(self.waiting.drain(..length));
        self.wanted -= length;
        if let Some((head, _)) = packet.split_first_chunk_mut() {
            encode_descriptor(
                head,
                &Descriptor {
                    length: length as u32,
                    channel: self.stream,
                    offset: 0,
                    flags: DescriptorFlags::empty(),
                },
            );
        }
        locked(to).write_all(&packet)
    }

    /// How many bytes were played. The server asks for as many as it played, and plays silence
    /// without asking while it has nothing.
    fn played(&self) -> u64 {
        self.asked.saturating_sub(self.ahead)
    }
}

fn locked<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(PoisonError::into_inner)
}

impl Server {
    /// Connects, and waits for a server that is still starting. `record` is given each piece of what
    /// a stream of `start_record` records, and the driver's thread is woken after it.
    pub fn connect(
        inputs: SyncSender<Input>,
        record: impl FnMut(&[u8]) + Send + 'static,
    ) -> Result<Self, Lost> {
        let to = connect(|| UnixStream::connect(socket()?)).map_err(lost)?;
        let mut from = BufReader::new(to.try_clone().map_err(lost)?);
        let version = greet(&to, &mut from).map_err(lost)?;
        let (answered, answers) = sync_channel(1);
        let to = Arc::new(Mutex::new(to));
        let playing = Arc::new(Mutex::new(None));
        let (writer, played) = (to.clone(), playing.clone());
        let mut play = move |command| play_on(&writer, &played, command);
        thread::spawn(move || {
            let Err(error) = listen(from, version, &answered, record, &mut play, &inputs);
            // An answer waited for ends first, since the driver's thread takes no input meanwhile.
            drop(answered);
            inputs.send(Input::Broken(lost(error))).ok();
        });
        Ok(Self {
            to,
            playing,
            version,
            asked: 0,
            answers,
        })
    }

    /// Has the server do something, and answers its reply once it did.
    fn ask(&mut self, command: &Command) -> Result<Vec<u8>, Lost> {
        self.asked = self.asked.wrapping_add(1);
        write_command_message(&mut *locked(&self.to), self.asked, command, self.version)
            .map_err(lost)?;
        let answer = self.answers.recv_timeout(ANSWER);
        let (number, said) = answer.map_err(|_| lost("it does not answer"))?;
        if number != self.asked {
            return Err(lost("it answers what was not asked"));
        }
        Ok(said)
    }

    /// Records what a source gives, in pieces of `piece` samples of each of its two channels, and
    /// answers the stream.
    pub fn start_record(&mut self, source: &CStr, piece: u32) -> Result<u32, Lost> {
        let frame = 2 * SAMPLE as u32;
        let said = self.ask(&Command::CreateRecordStream(RecordStreamParams {
            sample_spec: SampleSpec {
                format: SampleFormat::S16Le,
                channels: 2,
                sample_rate: RATE,
            },
            channel_map: ChannelMap::stereo(),
            source_name: Some(source.to_owned()),
            buffer_attr: BufferAttr {
                // The server drops what is above it and does not say so.
                max_length: RATE * frame,
                fragment_size: piece * frame,
                ..BufferAttr::default()
            },
            flags: StreamFlags {
                adjust_latency: true,
                no_move: true,
                ..StreamFlags::default()
            },
            props: named(Prop::MediaName),
            ..RecordStreamParams::default()
        }))?;
        let (_, made) =
            read_reply_message::<CreateRecordStreamReply>(&mut said.as_slice(), self.version)
                .map_err(lost)?;
        Ok(made.channel)
    }

    /// Ends a stream of `start_record`. No piece of it comes after this returns.
    pub fn end_record(&mut self, stream: u32) -> Result<(), Lost> {
        let said = self.ask(&Command::DeleteRecordStream(stream))?;
        read_ack_message(&mut said.as_slice()).map_err(lost)?;
        Ok(())
    }

    /// Starts to play into a sink, one channel. There is one such stream at a time.
    pub fn start_play(&mut self, sink: &CStr) -> Result<(), Lost> {
        let said = self.ask(&Command::CreatePlaybackStream(PlaybackStreamParams {
            sample_spec: SampleSpec {
                format: SampleFormat::S16Le,
                channels: 1,
                sample_rate: RATE,
            },
            channel_map: ChannelMap::mono(),
            sink_name: Some(sink.to_owned()),
            buffer_attr: BufferAttr {
                target_length: AHEAD * SAMPLE as u32,
                // With one the server waits for samples that are late, and with none it leaves them
                // out.
                pre_buffering: SAMPLE as u32,
                minimum_request_length: PLAYED_AT_ONCE * SAMPLE as u32,
                ..BufferAttr::default()
            },
            flags: StreamFlags {
                early_requests: true,
                no_move: true,
                ..StreamFlags::default()
            },
            props: named(Prop::MediaName),
            ..PlaybackStreamParams::default()
        }))?;
        let (_, made) =
            read_reply_message::<CreatePlaybackStreamReply>(&mut said.as_slice(), self.version)
                .map_err(lost)?;
        *locked(&self.playing) = Some(Playing {
            stream: made.channel,
            waiting: VecDeque::new(),
            wanted: made.requested_bytes as usize,
            asked: made.requested_bytes.into(),
            ahead: made.buffer_attr.target_length.into(),
        });
        Ok(())
    }

    /// Plays samples after those before them.
    pub fn play(&mut self, samples: &[u8]) -> Result<(), Lost> {
        let mut playing = locked(&self.playing);
        let Some(playing) = &mut *playing else {
            return Ok(());
        };
        playing.waiting.extend(samples);
        playing.give(&self.to).map_err(lost)
    }

    /// Plays silence after the samples, without which the server keeps the last of them, being less
    /// than it takes at a time.
    pub fn play_out(&mut self) -> Result<(), Lost> {
        self.play(&[0; 2 * MOST_AT_ONCE * SAMPLE])
    }

    /// How many samples were played, the silence of `play_out` too.
    pub fn played(&self) -> u64 {
        let playing = locked(&self.playing);
        playing.as_ref().map_or(0, Playing::played) / SAMPLE as u64
    }

    /// Ends the stream of `start_play`, and answers how many samples of it were played. No other is
    /// once this returns.
    pub fn end_play(&mut self) -> Result<u64, Lost> {
        let stream = locked(&self.playing).as_mut().map(|playing| {
            playing.waiting.clear();
            playing.stream
        });
        if let Some(stream) = stream {
            let said = self.ask(&Command::DeletePlaybackStream(stream))?;
            read_ack_message(&mut said.as_slice()).map_err(lost)?;
        }
        let played = self.played();
        locked(&self.playing).take();
        Ok(played)
    }
}

fn lost(why: impl Display) -> Lost {
    Lost::new(format!("the sound server: {why}"))
}

/// The path of the server's socket.
fn socket() -> io::Result<String> {
    let named = std::env::var("PULSE_SERVER").map_err(|e| other(format!("PULSE_SERVER: {e}")))?;
    named
        .strip_prefix("unix:")
        .map(Into::into)
        .ok_or_else(|| other(format!("PULSE_SERVER is no unix:<path>: {named}")))
}

fn other(why: String) -> io::Error {
    io::Error::other(why)
}

/// What the server shows a person of this program and of its streams.
fn named(what: Prop) -> Props {
    let mut props = Props::new();
    props.set(what, c"mica-device-driver");
    props
}

/// Begins a connection, and answers the version of the protocol both sides speak.
fn greet(mut to: &UnixStream, from: &mut BufReader<UnixStream>) -> Result<u16, ProtocolError> {
    let auth = Command::Auth(AuthParams {
        version: MAX_VERSION,
        cookie: vec![0; COOKIE],
        ..AuthParams::default()
    });
    write_command_message(&mut to, 0, &auth, MAX_VERSION)?;
    let (_, server) = read_reply_message::<AuthReply>(from, MAX_VERSION)?;
    let version = server.version.min(MAX_VERSION);
    let name = Command::SetClientName(named(Prop::ApplicationName));
    write_command_message(&mut to, 0, &name, version)?;
    read_reply_message::<SetClientNameReply>(from, version)?;
    Ok(version)
}

/// Does what the server says about the stream that plays.
fn play_on(
    to: &Mutex<UnixStream>,
    playing: &Mutex<Option<Playing>>,
    command: Command,
) -> io::Result<()> {
    let mut playing = locked(playing);
    // What is said of a stream that ended meanwhile is no longer of use.
    match (&mut *playing, command) {
        (Some(playing), Command::Request(asked)) if asked.channel == playing.stream => {
            playing.wanted += asked.length as usize;
            playing.asked += u64::from(asked.length);
            playing.give(to)
        }
        _ => Ok(()),
    }
}

/// Reads what the server sends until it ends. It never waits for the driver's thread, which may wait
/// for an answer.
fn listen(
    mut from: BufReader<UnixStream>,
    version: u16,
    answered: &SyncSender<Answer>,
    mut record: impl FnMut(&[u8]),
    play: &mut impl FnMut(Command) -> io::Result<()>,
    inputs: &SyncSender<Input>,
) -> Result<Infallible, ProtocolError> {
    loop {
        let mut packet = vec![0; DESCRIPTOR_SIZE];
        from.read_exact(&mut packet)?;
        let head = read_descriptor(&mut packet.as_slice())?;
        if head.length > LONGEST {
            return Err(ProtocolError::Invalid("its packet is too long".into()));
        }
        packet.resize(DESCRIPTOR_SIZE + head.length as usize, 0);
        let body = &mut packet[DESCRIPTOR_SIZE..];
        from.read_exact(body)?;
        if head.channel != CONTROL {
            record(body);
            // With no room for it the thread has other things to take, and looks after those.
            inputs.try_send(Input::Woken).ok();
            continue;
        }
        match Command::read_tag_prefixed(&mut &*body, version)? {
            (number, Command::Reply | Command::Error(_)) => {
                answered.try_send((number, packet)).ok();
            }
            (_, Command::RecordStreamKilled(_) | Command::PlaybackStreamKilled(_)) => {
                return Err(ProtocolError::Invalid("it ended a stream".into()));
            }
            (_, command) => play(command)?,
        }
    }
}
