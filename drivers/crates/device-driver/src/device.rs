//! What a device is to the driver's thread, which alone calls it.

use std::time::{Duration, Instant};

use x11rb::protocol::Event as ScreenEvent;

use crate::messages::driver::{Open, applied, driver_event, perform, ready};
use crate::screen::Lost;

/// The devices this program drives.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    Monitor,
    Pointer,
    Keyboard,
}

impl Kind {
    /// The device of an argument.
    pub fn named(name: &str) -> Option<Self> {
        match name {
            "monitor" => Some(Self::Monitor),
            "pointer" => Some(Self::Pointer),
            "keyboard" => Some(Self::Keyboard),
            _ => None,
        }
    }

    /// The device and its version, as the contract names it.
    pub fn capability(self) -> &'static str {
        match self {
            Self::Monitor => "monitor/v1alpha1",
            Self::Pointer => "pointer/v1alpha1",
            Self::Keyboard => "keyboard/v1alpha1",
        }
    }

    /// Whether something can be left down in it.
    pub fn holds(self) -> bool {
        self != Self::Monitor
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
}

/// One device. An error means that the screen is gone, which ends the program.
pub trait Device {
    /// Starts the device for a new host, or says why it cannot.
    fn open(&mut self, open: &Open) -> Result<Result<ready::Description, String>, Lost>;
    /// Does one step of an action, short enough for a stop to wait for. `at` is 0 at the first step
    /// and the device's own from then on.
    fn step(&mut self, action: &perform::Action, at: &mut usize) -> Result<Step, Lost>;
    /// Puts right what an action that ended, in whatever way, changed for its own time alone.
    fn settle(&mut self) -> Result<(), Lost>;
    /// Lets everything go, and returns once the screen has done it.
    fn neutral(&mut self) -> Result<(), Lost>;
    /// Whether anything is held.
    fn holds(&self) -> bool;
    /// What there is to tell now, and when to ask again when that is before anything else happens.
    fn observe(&mut self, now: Instant) -> Result<(Option<Observed>, Option<Instant>), Lost>;
    /// Takes an event of the screen.
    fn event(&mut self, event: &ScreenEvent, now: Instant) -> Result<(), Lost>;

    /// Turns the watch on or off; only a monitor has one.
    fn watch(&mut self, _on: bool) -> Result<(), Lost> {
        Ok(())
    }
    /// Has the next frame be whole and name `id`.
    fn send_whole(&mut self, _id: u64) {}
    /// Takes a slot back.
    fn release_slot(&mut self, _slot: u32) {}
}
