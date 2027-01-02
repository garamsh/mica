//! The connection to the compositor that `WAYLAND_DISPLAY` names, and what every device asks of it.

use std::fmt::Display;
use std::fs::File;
use std::io;
use std::os::fd::{BorrowedFd, OwnedFd};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{SyncSender, TrySendError};
use std::thread;

use rustix::event::{PollFd, PollFlags, poll};
use rustix::fs::{MemfdFlags, memfd_create};
use wayland_client::backend::protocol::Message;
use wayland_client::backend::{Backend, ObjectData, ObjectId, WaylandError};
use wayland_client::globals::{GlobalList, GlobalListContents, registry_queue_init};
use wayland_client::protocol::wl_display;
use wayland_client::protocol::wl_registry::WlRegistry;
use wayland_client::{Connection, Dispatch, EventQueue, Proxy, QueueHandle};

use crate::device::{Lost, connect};
use crate::host::Input;

pub fn lost(why: impl Display) -> Lost {
    Lost::new(format!("the Wayland compositor: {why}"))
}

/// What takes the events of one device.
pub trait Events: Dispatch<WlRegistry, GlobalListContents> + 'static {}

impl<S: Dispatch<WlRegistry, GlobalListContents> + 'static> Events for S {}

/// What the compositor offers, and the events of one device, which `S` takes.
pub struct Screen<S> {
    conn: Connection,
    globals: GlobalList,
    events: EventQueue<S>,
}

/// Every device asks for all it needs when it starts, so what comes and goes later is nothing to it.
macro_rules! ignore_the_registry {
    ($state:ty) => {
        impl
            wayland_client::Dispatch<
                wayland_client::protocol::wl_registry::WlRegistry,
                wayland_client::globals::GlobalListContents,
            > for $state
        {
            fn event(
                _: &mut Self,
                _: &wayland_client::protocol::wl_registry::WlRegistry,
                _: wayland_client::protocol::wl_registry::Event,
                _: &wayland_client::globals::GlobalListContents,
                _: &wayland_client::Connection,
                _: &wayland_client::QueueHandle<Self>,
            ) {
            }
        }
    };
}
pub(super) use ignore_the_registry;

impl<S: Events> Screen<S> {
    /// Connects, and waits for a compositor that is still starting.
    pub fn connect() -> Result<Self, Lost> {
        connect(Self::connect_now)
    }

    pub fn connect_now() -> Result<Self, Lost> {
        let conn = Connection::connect_to_env().map_err(lost)?;
        let (globals, events) = registry_queue_init(&conn).map_err(lost)?;
        Ok(Self {
            conn,
            globals,
            events,
        })
    }

    pub fn requests(&self) -> QueueHandle<S> {
        self.events.handle()
    }

    /// Binds what the compositor has one of, in `version` or a later one it also is.
    pub fn bind<I>(&self, version: std::ops::RangeInclusive<u32>) -> Result<I, Lost>
    where
        I: Proxy + 'static,
        S: Dispatch<I, ()>,
    {
        self.globals
            .bind(&self.requests(), version, ())
            .map_err(|e| lost(format_args!("{}: {e}", I::interface().name)))
    }

    /// Sends its end to `inputs`, and says when something came for `take`.
    pub fn listen(&self, inputs: SyncSender<Input>) {
        let conn = self.conn.clone();
        thread::spawn(move || {
            loop {
                match read(&conn, || false) {
                    Ok(0) => {}
                    // One that waits already says the same.
                    Ok(_) => match inputs.try_send(Input::Woken) {
                        Ok(()) | Err(TrySendError::Full(_)) => {}
                        Err(TrySendError::Disconnected(_)) => return,
                    },
                    Err(why) => {
                        inputs.send(Input::Broken(why)).ok();
                        return;
                    }
                }
            }
        });
    }

    /// Has `state` take what came, and sends what was asked.
    pub fn take(&mut self, state: &mut S) -> Result<(), Lost> {
        self.events.dispatch_pending(state).map_err(lost)?;
        // What is not sent goes once the compositor reads again, with what is asked next.
        self.send().map(|_| ())
    }

    /// Sends what was asked, and says whether the compositor has room for all of it.
    fn send(&self) -> Result<bool, Lost> {
        match self.conn.flush() {
            Ok(()) => Ok(true),
            Err(WaylandError::Io(e)) if e.kind() == io::ErrorKind::WouldBlock => Ok(false),
            Err(e) => Err(lost(e)),
        }
    }

    /// Returns once the compositor has done everything asked before, and `state` has taken what came
    /// of it. `EventQueue::roundtrip` would wait for ever for an answer that the thread of `listen` read
    /// between its look at the queue and its wait.
    pub fn sync(&mut self, state: &mut S) -> Result<(), Lost> {
        let answer = Arc::new(Answer(AtomicBool::new(false)));
        self.conn
            .send_request(
                &self.conn.display(),
                wl_display::Request::Sync {},
                Some(answer.clone()),
            )
            .map_err(lost)?;
        while !self.send()? {
            wait(self.conn.backend().poll_fd(), PollFlags::OUT)?;
        }
        while !answer.came() {
            read(&self.conn, || answer.came())?;
        }
        self.events.dispatch_pending(state).map_err(lost)?;
        Ok(())
    }
}

/// Whether the compositor answered a request that asks for nothing else.
struct Answer(AtomicBool);

impl Answer {
    fn came(&self) -> bool {
        self.0.load(Ordering::Acquire)
    }
}

impl ObjectData for Answer {
    fn event(
        self: Arc<Self>,
        _: &Backend,
        _: Message<ObjectId, OwnedFd>,
    ) -> Option<Arc<dyn ObjectData>> {
        self.0.store(true, Ordering::Release);
        None
    }

    fn destroyed(&self, _: ObjectId) {}
}

/// Waits for events unless what is waited for `came`, and answers how many came for a device.
fn read(conn: &Connection, came: impl Fn() -> bool) -> Result<usize, Lost> {
    let Some(ready) = conn.prepare_read() else {
        return conn.backend().dispatch_inner_queue().map_err(lost);
    };
    // From here on no other thread takes an event away.
    if came() {
        return Ok(0);
    }
    wait(ready.connection_fd(), PollFlags::IN)?;
    match ready.read() {
        // The other thread that waited read it.
        Err(WaylandError::Io(e)) if e.kind() == io::ErrorKind::WouldBlock => Ok(0),
        read => read.map_err(lost),
    }
}

fn wait(socket: BorrowedFd<'_>, until: PollFlags) -> Result<(), Lost> {
    loop {
        match poll(&mut [PollFd::new(&socket, until)], None) {
            Err(rustix::io::Errno::INTR) => {}
            polled => return polled.map(|_| ()).map_err(lost),
        }
    }
}

/// A file in memory, for a compositor to map.
pub fn memory(name: &str, length: usize) -> io::Result<File> {
    let file = File::from(memfd_create(name, MemfdFlags::CLOEXEC)?);
    file.set_len(length as u64)?;
    Ok(file)
}
