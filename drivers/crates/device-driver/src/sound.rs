//! The connection to the computer's sound server, by the PulseAudio protocol that PipeWire speaks on
//! the socket `PULSE_SERVER` names.

use std::convert::Infallible;
use std::ffi::CStr;
use std::fmt::Display;
use std::io::{self, BufReader, Read};
use std::os::unix::net::UnixStream;
use std::sync::mpsc::{Receiver, SyncSender, sync_channel};
use std::thread;
use std::time::Duration;

use pulseaudio::protocol::stream::{BufferAttr, StreamFlags};
use pulseaudio::protocol::{
    AuthParams, AuthReply, ChannelMap, Command, CreateRecordStreamReply, DESCRIPTOR_SIZE,
    MAX_VERSION, Prop, Props, ProtocolError, RecordStreamParams, SampleFormat, SampleSpec,
    SetClientNameReply, read_ack_message, read_descriptor, read_reply_message,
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

/// The sound server, for the driver's thread.
pub struct Server {
    to: UnixStream,
    version: u16,
    asked: u32,
    answers: Receiver<Answer>,
}

/// The number of a question and the server's reply to it.
type Answer = (u32, Vec<u8>);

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
        thread::spawn(move || {
            let Err(error) = listen(from, version, &answered, record, &inputs);
            // An answer waited for ends first, since the driver's thread takes no input meanwhile.
            drop(answered);
            inputs.send(Input::Broken(lost(error))).ok();
        });
        Ok(Self {
            to,
            version,
            asked: 0,
            answers,
        })
    }

    /// Has the server do something, and answers its reply once it did.
    fn ask(&mut self, command: &Command) -> Result<Vec<u8>, Lost> {
        self.asked = self.asked.wrapping_add(1);
        write_command_message(&mut &self.to, self.asked, command, self.version).map_err(lost)?;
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

/// Reads what the server sends until it ends. It never waits for the driver's thread, which may wait
/// for an answer.
fn listen(
    mut from: BufReader<UnixStream>,
    version: u16,
    answered: &SyncSender<Answer>,
    mut record: impl FnMut(&[u8]),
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
            (_, Command::RecordStreamKilled(_)) => {
                return Err(ProtocolError::Invalid("it ended a stream".into()));
            }
            _ => {}
        }
    }
}
