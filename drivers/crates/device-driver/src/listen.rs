//! Takes the host's connections, and reads each on a thread of its own.

use std::io::{self, Read, Write};
use std::net::Shutdown;
use std::os::unix::net::{UnixListener, UnixStream};
use std::sync::mpsc::{SyncSender, sync_channel};
use std::thread;
use std::time::Duration;

use prost::Message;
use vsock::{VMADDR_CID_ANY, VMADDR_CID_HOST, VsockListener, VsockStream};

use crate::device::Kind;
use crate::host::Input;
use crate::messages::driver::{Channel, HostMessage, Preamble, StopRequest};
use crate::messages::{perform_has_unknown, read};

/// How long a connection may take to say what it is for.
const PREAMBLE: Duration = Duration::from_secs(5);

/// One connection of the host.
pub trait Stream: Read + Write + Send {
    fn another(&self) -> io::Result<Box<dyn Stream>>;
    fn end(&self);
    fn wait_at_most(&self, time: Option<Duration>) -> io::Result<()>;
}

macro_rules! stream {
    ($stream:ty) => {
        impl Stream for $stream {
            fn another(&self) -> io::Result<Box<dyn Stream>> {
                Ok(Box::new(self.try_clone()?))
            }
            fn end(&self) {
                // It fails on a connection that has ended.
                self.shutdown(Shutdown::Both).ok();
            }
            fn wait_at_most(&self, time: Option<Duration>) -> io::Result<()> {
                self.set_read_timeout(time)
            }
        }
    };
}

stream!(UnixStream);
stream!(VsockStream);

/// Where the host connects.
pub enum Listener {
    Vsock(VsockListener),
    Unix(UnixListener),
}

impl Listener {
    /// Listens on a port of this virtual machine.
    pub fn vsock(port: u32) -> io::Result<Self> {
        VsockListener::bind_with_cid_port(VMADDR_CID_ANY, port).map(Self::Vsock)
    }

    /// Listens on a Unix socket.
    pub fn unix(path: &str) -> io::Result<Self> {
        UnixListener::bind(path).map(Self::Unix)
    }

    /// Takes the next connection, or none when another program than the host connected.
    fn accept(&self) -> io::Result<Option<Box<dyn Stream>>> {
        match self {
            Self::Vsock(listener) => {
                let (stream, from) = listener.accept()?;
                Ok((from.cid() == VMADDR_CID_HOST).then(|| Box::new(stream) as _))
            }
            Self::Unix(listener) => Ok(Some(Box::new(listener.accept()?.0))),
        }
    }

    /// Sends what the host's connections bring to `inputs`.
    pub fn listen(self, kind: Kind, inputs: SyncSender<Input>) {
        thread::spawn(move || {
            for id in 0.. {
                match self.accept() {
                    Ok(Some(stream)) => {
                        let inputs = inputs.clone();
                        // What ends a connection ends its thread, and Left tells the driver's.
                        thread::spawn(move || {
                            serve(kind, id, stream, &inputs).ok();
                            inputs.send(Input::Left(id)).ok();
                        });
                    }
                    Ok(None) => {}
                    Err(error) => {
                        inputs
                            .send(Input::Broken(format!("take a connection: {error}")))
                            .ok();
                        return;
                    }
                }
            }
        });
    }
}

fn serve(
    kind: Kind,
    id: u64,
    mut stream: Box<dyn Stream>,
    inputs: &SyncSender<Input>,
) -> io::Result<()> {
    stream.wait_at_most(Some(PREAMBLE))?;
    let preamble = Preamble::decode(read(&mut stream)?.as_slice())?;
    if preamble.kind != kind.capability() {
        return Ok(());
    }
    stream.wait_at_most(None)?;
    let channel = preamble.channel();
    let (joined, partner_came) = sync_channel(1);
    let join = Input::Join {
        id,
        channel,
        pair: preamble.pair,
        stream: stream.another()?,
        joined,
    };
    let over = |_| io::Error::other("the driver is over");
    inputs.send(join).map_err(over)?;
    // Nothing is read before the pair is complete, so nothing is done without a stop connection.
    if partner_came.recv().is_err() {
        return Ok(());
    }
    loop {
        let data = read(&mut stream)?;
        let input = if channel == Channel::Stop {
            Input::Stop(id, StopRequest::decode(data.as_slice())?.epoch)
        } else {
            let unknown = perform_has_unknown(&data);
            Input::Host(id, Box::new(HostMessage::decode(data.as_slice())?), unknown)
        };
        inputs.send(input).map_err(over)?;
    }
}
