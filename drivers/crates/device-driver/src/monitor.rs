//! The monitor: the picture of the screen, told when it changes, whichever server the screen has.

use std::ops::Range;
use std::time::Instant;

use x11rb::protocol::Event as ScreenEvent;

use crate::device::{Device, Lost, Observed, Step};
use crate::memory::{Memory, Slots};
use crate::messages::driver::{Open, applied, driver_event, perform, ready};
use crate::messages::monitor::{
    Applied, Description, Format, Frame, Rect, Size, Slot, action::Action, frame::Pixels,
};

/// Every picture is of pixels of four bytes, blue first, in rows with nothing between them.
pub const PIXEL: usize = 4;
/// The most pixels a side may have.
pub const MAX_SIDE: u32 = 16384;
const MIN_SIDE: u32 = 64;
/// The most parts a frame lists; more are told as the one that holds them.
const MAX_RECTS: usize = 32;

/// What changed on a screen.
#[derive(Default)]
pub struct Changes {
    pub parts: Vec<Rect>,
    /// How many redraws made them.
    pub redraws: u64,
    /// When a redraw that goes on is over, if nothing more comes of it.
    pub again: Option<Instant>,
}

/// The picture of a screen, as its server gives it.
pub trait Picture {
    /// The size the screen has now.
    fn size(&self) -> (u32, u32);
    /// Asks for that size anew.
    fn measure(&mut self) -> Result<(), Lost>;
    /// The largest size it can be given, where a slot has `slot_bytes`.
    fn largest(&self, slot_bytes: usize) -> (u32, u32);
    /// Gives it a size that is not larger.
    fn resize(&mut self, to: (u32, u32)) -> Result<(), Lost>;
    /// Begins to learn what changes, or ends it.
    fn watch(&mut self, on: bool) -> Result<(), Lost>;
    /// What changed since it was asked last, of the redraws that are over.
    fn changes(&mut self, now: Instant) -> Result<Changes, Lost>;
    /// Has these rows of the memory show the screen with all changes told so far, and answers when the
    /// screen showed it, by the monotonic clock. None when there is no such picture yet; what brings
    /// it wakes the driver.
    fn take(&mut self, rows: &Range<usize>) -> Result<Option<u64>, Lost>;
    fn memory(&self) -> &Memory;
    /// Takes an event of an X screen.
    fn event(&mut self, _event: &ScreenEvent, _now: Instant) -> Result<(), Lost> {
        Ok(())
    }
}

/// What is on while the host watches.
struct Watching {
    /// What changed since the last frame.
    rects: Vec<Rect>,
    /// The redraws taken since the last frame.
    redraws: u64,
    whole: bool,
    answers: u64,
}

pub struct Monitor<P> {
    picture: P,
    /// The size of the last frame, or of the first there will be.
    size: (u32, u32),
    largest: (u32, u32),
    slots: Option<Slots>,
    watching: Option<Watching>,
}

/// One rectangle that holds all.
fn around(rects: &[Rect]) -> Option<Rect> {
    let left = rects.iter().map(|r| r.x).min()?;
    let top = rects.iter().map(|r| r.y).min()?;
    let right = rects.iter().map(|r| r.x + r.width).max()?;
    let bottom = rects.iter().map(|r| r.y + r.height).max()?;
    Some(Rect {
        x: left,
        y: top,
        width: right - left,
        height: bottom - top,
    })
}

pub fn bytes((width, height): (u32, u32)) -> usize {
    width as usize * height as usize * PIXEL
}

fn message((width, height): (u32, u32)) -> Size {
    Size { width, height }
}

impl<P: Picture> Monitor<P> {
    pub fn new(picture: P) -> Self {
        let size = picture.size();
        Self {
            picture,
            size,
            largest: size,
            slots: None,
            watching: None,
        }
    }

    /// Takes the screen's size, and has the next frame be whole when it is a new one.
    fn measure(&mut self) {
        let size = self.picture.size();
        if size != self.size {
            self.size = size;
            if let Some(watching) = &mut self.watching {
                watching.whole = true;
            }
        }
    }

    fn resize(&mut self, to: (u32, u32)) -> Result<Result<(), String>, Lost> {
        let fits = |side: u32, most: u32| (MIN_SIDE..=most).contains(&side);
        if !fits(to.0, self.largest.0) || !fits(to.1, self.largest.1) {
            return Ok(Err(format!(
                "{}x{} is not between {MIN_SIDE}x{MIN_SIDE} and {}x{}",
                to.0, to.1, self.largest.0, self.largest.1
            )));
        }
        if to != self.picture.size() {
            self.picture.resize(to)?;
        }
        self.measure();
        Ok(Ok(()))
    }

    /// Takes what changed, and answers when to ask again.
    fn gather(&mut self, now: Instant) -> Result<Option<Instant>, Lost> {
        if self.watching.is_none() {
            return Ok(None);
        }
        let changes = self.picture.changes(now)?;
        self.measure();
        if let Some(watching) = &mut self.watching {
            watching.redraws += changes.redraws;
            watching.rects.extend(changes.parts);
            if watching.rects.len() > MAX_RECTS {
                watching.rects = around(&watching.rects).into_iter().collect();
            }
        }
        Ok(changes.again)
    }

    /// Writes the picture to a free slot, when there is something new and a slot for it.
    fn frame(&mut self) -> Result<Option<Observed>, Lost> {
        let ready = |w: &Watching| w.whole || w.answers != 0 || !w.rects.is_empty();
        if !self.watching.as_ref().is_some_and(ready) {
            return Ok(None);
        }
        let length = bytes(self.size);
        let Some(slot) = self
            .slots
            .as_ref()
            .filter(|slots| length <= slots.slot_bytes)
            .and_then(Slots::free)
        else {
            return Ok(None);
        };
        let whole = self.watching.as_ref().is_some_and(|w| w.whole);
        let changed = self.watching.as_ref().and_then(|w| around(&w.rects));
        let rows = match changed {
            _ if whole => 0..self.size.1 as usize,
            Some(part) => part.y as usize..(part.y + part.height) as usize,
            None => 0..0,
        };
        let Some(happened_ns) = self.picture.take(&rows)? else {
            // A program in the guest may have changed the screen's size a moment ago.
            self.measure();
            return Ok(None);
        };
        let (Some(slots), Some(watching)) = (&mut self.slots, &mut self.watching) else {
            return Ok(None);
        };
        let stride = self.size.0 as usize * PIXEL;
        slots.changed(&rows);
        slots.write(slot, self.picture.memory(), stride, self.size.1 as usize);
        let rects = std::mem::take(&mut watching.rects);
        watching.whole = false;
        let frame = Frame {
            size: Some(message(self.size)),
            format: Format::Xrgb8888.into(),
            stride: stride as u32,
            // Every frame here holds the whole picture.
            whole: true,
            damage: if whole { Vec::new() } else { rects },
            pixels: Some(Pixels::Slot(Slot {
                pool: slots.pool,
                slot: slot as u32,
                length: length as u64,
            })),
            // This frame shows the last of the redraws.
            skipped: std::mem::take(&mut watching.redraws).saturating_sub(1),
        };
        Ok(Some(Observed {
            event: driver_event::Event::Frame(frame),
            answers: std::mem::take(&mut watching.answers),
            happened_ns,
        }))
    }
}

impl<P: Picture> Device for Monitor<P> {
    fn open(&mut self, open: &Open) -> Result<Result<ready::Description, String>, Lost> {
        self.slots = None;
        self.picture.measure()?;
        self.measure();
        let Some(memory) = &open.memory else {
            return Ok(Err("the monitor needs shared memory".into()));
        };
        let slots = match Slots::open(memory) {
            Ok(slots) => slots,
            Err(why) => return Ok(Err(why)),
        };
        self.largest = self.picture.largest(slots.slot_bytes);
        // A screen that could grow beyond the slots keeps its size.
        let max_size = (bytes(self.largest) <= slots.slot_bytes).then(|| message(self.largest));
        if bytes(self.size) > slots.slot_bytes {
            return Ok(Err(format!(
                "a slot of {} bytes does not hold the {}x{} picture",
                slots.slot_bytes, self.size.0, self.size.1
            )));
        }
        self.slots = Some(slots);
        Ok(Ok(ready::Description::Monitor(Description {
            size: Some(message(self.size)),
            max_size,
            formats: vec![Format::Xrgb8888.into()],
            max_readers: 0,
        })))
    }

    fn step(&mut self, action: &perform::Action, _: &mut usize) -> Result<Step, Lost> {
        let size = match action {
            perform::Action::Monitor(action) => match &action.action {
                Some(Action::Resize(resize)) => resize.size,
                None => None,
            },
            _ => return Ok(Step::Failed("the monitor does not take the action".into())),
        };
        let Some(size) = size else {
            return Ok(Step::Failed("a size is required".into()));
        };
        if self
            .slots
            .as_ref()
            .is_some_and(|s| bytes(self.largest) > s.slot_bytes)
        {
            return Ok(Step::Failed("the monitor's size is fixed".into()));
        }
        Ok(match self.resize((size.width, size.height))? {
            Ok(()) => Step::Done(applied::Applied::Monitor(Applied {
                size: Some(message(self.size)),
            })),
            Err(why) => Step::Failed(why),
        })
    }

    fn settle(&mut self) -> Result<(), Lost> {
        Ok(())
    }

    fn neutral(&mut self) -> Result<(), Lost> {
        Ok(())
    }

    fn holds(&self) -> bool {
        false
    }

    fn watch(&mut self, on: bool) -> Result<(), Lost> {
        self.watching = on.then(|| Watching {
            rects: Vec::new(),
            redraws: 0,
            whole: true,
            answers: 0,
        });
        self.picture.watch(on)
    }

    fn send_whole(&mut self, id: u64) {
        if let Some(watching) = &mut self.watching {
            watching.answers = id;
        }
    }

    fn release_slot(&mut self, slot: u32) {
        if let Some(slots) = &mut self.slots {
            slots.release(slot);
        }
    }

    fn observe(&mut self, now: Instant) -> Result<(Option<Observed>, Option<Instant>), Lost> {
        let again = self.gather(now)?;
        if again.is_some() {
            return Ok((None, again));
        }
        Ok((self.frame()?, None))
    }

    fn event(&mut self, event: &ScreenEvent, now: Instant) -> Result<(), Lost> {
        self.picture.event(event, now)
    }
}
