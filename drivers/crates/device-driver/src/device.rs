//! What a device is to the driver's thread, which alone calls it.

use std::thread;
use std::time::{Duration, Instant};

use rustix::time::{ClockId, clock_gettime};
use x11rb::protocol::Event as ScreenEvent;

use crate::messages::driver::{Open, applied, driver_event, perform, ready};
use crate::messages::microphone::Sound;

/// How long the server of a device may take to start.
const START: Duration = Duration::from_secs(30);
const RETRY: Duration = Duration::from_millis(100);

/// What a device lives on is gone, or refused what a driver cannot do without.
#[derive(Debug, thiserror::Error)]
#[error("{0}")]
pub struct Lost(String);

impl Lost {
    pub fn new(why: impl Into<String>) -> Self {
        Self(why.into())
    }
}

/// Connects to a server, and waits for one that is still starting.
pub fn connect<T, E>(mut now: impl FnMut() -> Result<T, E>) -> Result<T, E> {
    let begun = Instant::now();
    loop {
        match now() {
            Err(_) if begun.elapsed() < START => thread::sleep(RETRY),
            result => return result,
        }
    }
}

/// What a screen is drawn by.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Server {
    X,
    Wayland,
}

/// The devices this program drives.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    Monitor,
    Pointer,
    Keyboard,
    Speaker,
    Microphone,
    Elements,
}

impl Kind {
    /// The device of an argument.
    pub fn named(name: &str) -> Option<Self> {
        match name {
            "monitor" => Some(Self::Monitor),
            "pointer" => Some(Self::Pointer),
            "keyboard" => Some(Self::Keyboard),
            "speaker" => Some(Self::Speaker),
            "microphone" => Some(Self::Microphone),
            "elements" => Some(Self::Elements),
            _ => None,
        }
    }

    /// The device and its version, as the contract names it.
    pub fn capability(self) -> &'static str {
        match self {
            Self::Monitor => "monitor/v1alpha1",
            Self::Pointer => "pointer/v1alpha1",
            Self::Keyboard => "keyboard/v1alpha1",
            Self::Speaker => "speaker/v1alpha1",
            Self::Microphone => "microphone/v1alpha1",
            Self::Elements => "elements/v1alpha1",
        }
    }

    /// Whether there is a driver of it for the server. A sound server is not asked what draws the
    /// screen.
    pub fn is_of(self, server: Server) -> bool {
        match server {
            Server::X => true,
            Server::Wayland => matches!(self, Self::Monitor | Self::Pointer | Self::Keyboard),
        }
    }

    /// Whether something can be left down in it.
    pub fn holds(self) -> bool {
        matches!(self, Self::Pointer | Self::Keyboard)
    }
}

/// How far an action got in one step.
pub enum Step {
    Done(applied::Applied),
    /// It cannot be done, with why.
    Failed(String),
    /// It goes on after a while, with what is done of it.
    More(applied::Applied, Duration),
}

/// What a device observed.
pub struct Observed {
    pub event: driver_event::Event,
    /// The `SendWhole` it answers, or 0.
    pub answers: u64,
    /// When it happened, by the monotonic clock.
    pub happened_ns: u64,
}

impl Observed {
    /// What happened now, and answers nothing.
    pub fn now(event: driver_event::Event) -> Self {
        Self {
            event,
            answers: 0,
            happened_ns: monotonic_ns(),
        }
    }
}

/// The time of the monotonic clock.
pub fn monotonic_ns() -> u64 {
    let now = clock_gettime(ClockId::Monotonic);
    now.tv_sec as u64 * 1_000_000_000 + now.tv_nsec as u64
}

/// One device. An error ends the program.
pub trait Device {
    /// Starts the device for a new host, or says why it cannot.
    fn open(&mut self, open: &Open) -> Result<Result<ready::Description, String>, Lost>;
    /// Does one step of an action, short enough for a stop to wait for. `at` is 0 at the first step
    /// and the device's own from then on.
    fn step(&mut self, action: &perform::Action, at: &mut usize) -> Result<Step, Lost>;
    /// Puts right what an action that ended, in whatever way, changed for its own time alone.
    fn settle(&mut self) -> Result<(), Lost>;
    /// Lets everything go, and returns once that is done.
    fn neutral(&mut self) -> Result<(), Lost>;
    /// Whether anything is held.
    fn holds(&self) -> bool;
    /// What there is to tell now, and when to ask again when that is before anything else happens.
    fn observe(&mut self, now: Instant) -> Result<(Option<Observed>, Option<Instant>), Lost>;

    /// Takes a piece of the sound of the action whose next step follows.
    fn hear(&mut self, _sound: Sound) {}
    /// What was done of the action that was last, for one that goes on between its steps.
    fn applied(&self) -> Option<applied::Applied> {
        None
    }
    /// Takes an event of the screen.
    fn event(&mut self, _event: &ScreenEvent, _now: Instant) -> Result<(), Lost> {
        Ok(())
    }
    /// Learns the number of the event that what it observed last was told in.
    fn told(&mut self, _sequence: u64) {}
    /// Turns the watch on or off; only a monitor, a speaker and the elements have one.
    fn watch(&mut self, _on: bool) -> Result<(), Lost> {
        Ok(())
    }
    /// Has the next frame or tree be whole and name `id`.
    fn send_whole(&mut self, _id: u64) {}
    /// Takes a slot back.
    fn release_slot(&mut self, _slot: u32) {}
}
