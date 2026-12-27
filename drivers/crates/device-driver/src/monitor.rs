//! The monitor: the picture of the X screen, taken when XDamage says it changed.

use std::ops::Range;
use std::os::fd::OwnedFd;
use std::time::{Duration, Instant};

use rustix::fs::{MemfdFlags, ftruncate, memfd_create};
use x11rb::connection::Connection;
use x11rb::protocol::Event as ScreenEvent;
use x11rb::protocol::damage::{ConnectionExt as _, Damage, ReportLevel};
use x11rb::protocol::randr::{self, ConnectionExt as _, ModeInfo, NotifyMask};
use x11rb::protocol::shm::{ConnectionExt as _, Seg};
use x11rb::protocol::xfixes::{ConnectionExt as _, Region};
use x11rb::protocol::xproto::{ImageFormat, ImageOrder};

use crate::device::{Device, Observed, Step};
use crate::memory::{Memory, Slots};
use crate::messages::driver::{Open, applied, driver_event, perform, ready};
use crate::messages::monitor::{
    Applied, Description, Format, Frame, Rect, Size, Slot, action::Action, frame::Pixels,
};
use crate::screen::{Lost, Screen};

/// The parts of one redraw come one after another. A frame waits until none came for `QUIET`, and no
/// longer than `LONGEST` after the first.
const QUIET: Duration = Duration::from_millis(1);
const LONGEST: Duration = Duration::from_millis(5);

const PIXEL: usize = 4;
/// The most pixels a side may have.
const MAX_SIDE: u32 = 16384;
const MIN_SIDE: u32 = 64;
/// The most parts a frame lists; more are told as the one that holds them.
const MAX_RECTS: usize = 32;

/// What the names of the modes this driver makes begin with.
const MODE: &str = "mica-";

/// The memory the X server writes the picture to.
struct Picture {
    segment: Seg,
    memory: Memory,
    bytes: usize,
}

/// A redraw that is not taken yet: when its first and its last part came.
#[derive(Clone, Copy)]
struct Redraw {
    first: Instant,
    last: Instant,
}

impl Redraw {
    /// The redraw with one more part, which came now.
    fn with(before: Option<Self>, now: Instant) -> Self {
        Self {
            first: before.map_or(now, |redraw| redraw.first),
            last: now,
        }
    }

    /// When it is taken, if no other part comes.
    fn over(self) -> Instant {
        (self.last + QUIET).min(self.first + LONGEST)
    }
}

/// What is on while the host watches.
struct Watching {
    damage: Damage,
    redraw: Option<Redraw>,
    /// What changed since the last frame.
    rects: Vec<Rect>,
    /// The redraws taken since the last frame.
    redraws: u64,
    whole: bool,
    answers: u64,
}

pub struct Monitor {
    screen: Screen,
    region: Region,
    size: (u32, u32),
    largest: (u32, u32),
    picture: Picture,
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

/// The part of a damaged rectangle that is on the screen.
fn on_screen(r: &x11rb::protocol::xproto::Rectangle, size: (u32, u32)) -> Option<Rect> {
    let clip = |at: i16, length: u16, most: u32| {
        let start = i64::from(at).clamp(0, most.into());
        let end = (i64::from(at) + i64::from(length)).clamp(0, most.into());
        (start as u32, (end - start) as u32)
    };
    let (x, width) = clip(r.x, r.width, size.0);
    let (y, height) = clip(r.y, r.height, size.1);
    (width > 0 && height > 0).then_some(Rect {
        x,
        y,
        width,
        height,
    })
}

fn bytes((width, height): (u32, u32)) -> usize {
    width as usize * height as usize * PIXEL
}

fn message((width, height): (u32, u32)) -> Size {
    Size { width, height }
}

fn picture(screen: &Screen, bytes: usize) -> Result<Picture, Lost> {
    let failed = |e: std::io::Error| Lost::new(format!("memory for the picture: {e}"));
    let file: OwnedFd =
        memfd_create("mica-monitor", MemfdFlags::CLOEXEC).map_err(|e| failed(e.into()))?;
    ftruncate(&file, bytes as u64).map_err(|e| failed(e.into()))?;
    let file = std::fs::File::from(file);
    let memory = Memory::map(&file, bytes).map_err(failed)?;
    let segment = screen.conn.generate_id()?;
    screen
        .conn
        .shm_attach_fd(segment, OwnedFd::from(file), false)?
        .check()?;
    Ok(Picture {
        segment,
        memory,
        bytes,
    })
}

impl Monitor {
    pub fn new(screen: Screen) -> Result<Self, Lost> {
        for extension in [
            x11rb::protocol::damage::X11_EXTENSION_NAME,
            x11rb::protocol::randr::X11_EXTENSION_NAME,
            x11rb::protocol::shm::X11_EXTENSION_NAME,
            x11rb::protocol::xfixes::X11_EXTENSION_NAME,
        ] {
            screen.needs(extension)?;
        }
        let conn = &screen.conn;
        conn.xfixes_query_version(5, 0)?.reply()?;
        conn.damage_query_version(1, 1)?.reply()?;
        conn.randr_query_version(1, 3)?.reply()?;
        let setup = conn.setup();
        let root = setup
            .roots
            .iter()
            .find(|root| root.root == screen.root)
            .ok_or_else(|| Lost::new("it has no root window"))?;
        let format = setup
            .pixmap_formats
            .iter()
            .find(|f| f.depth == root.root_depth);
        let blue_first = root
            .allowed_depths
            .iter()
            .flat_map(|depth| &depth.visuals)
            .any(|v| {
                v.visual_id == root.root_visual && v.red_mask == 0xff_0000 && v.blue_mask == 0xff
            });
        if format.is_none_or(|f| f.bits_per_pixel != 32)
            || setup.image_byte_order != ImageOrder::LSB_FIRST
            || !blue_first
        {
            return Err(Lost::new("its pixels are not four bytes, blue first"));
        }
        let region = conn.generate_id()?;
        conn.xfixes_create_region(region, &[])?.check()?;
        conn.randr_select_input(screen.root, NotifyMask::SCREEN_CHANGE)?;
        let size = screen.size()?;
        let range = conn.randr_get_screen_size_range(screen.root)?.reply()?;
        let side = |most: u16, now: u32| u32::from(most).clamp(now, MAX_SIDE.max(now));
        let largest = (
            side(range.max_width, size.0),
            side(range.max_height, size.1),
        );
        let picture = picture(&screen, bytes(size))?;
        Ok(Self {
            region,
            size,
            largest,
            picture,
            slots: None,
            watching: None,
            screen,
        })
    }

    /// Takes the screen's size, and has the next frame be whole when it is a new one.
    fn measure(&mut self) -> Result<(), Lost> {
        let size = self.screen.size()?;
        if size == self.size {
            return Ok(());
        }
        self.size = size;
        if bytes(size) > self.picture.bytes {
            self.screen.conn.shm_detach(self.picture.segment)?;
            self.picture = picture(&self.screen, bytes(size))?;
        }
        if let Some(watching) = &mut self.watching {
            watching.whole = true;
        }
        Ok(())
    }

    fn resize(&mut self, to: (u32, u32)) -> Result<Result<(), String>, Lost> {
        let fits = |side: u32, most: u32| (MIN_SIDE..=most).contains(&side);
        if !fits(to.0, self.largest.0) || !fits(to.1, self.largest.1) {
            return Ok(Err(format!(
                "{}x{} is not between {MIN_SIDE}x{MIN_SIDE} and {}x{}",
                to.0, to.1, self.largest.0, self.largest.1
            )));
        }
        if to != self.size {
            self.set_mode(to)?;
        }
        self.measure()?;
        Ok(Ok(()))
    }

    /// Gives the screen's one output a mode of the size.
    fn set_mode(&self, to: (u32, u32)) -> Result<(), Lost> {
        let (conn, root) = (&self.screen.conn, self.screen.root);
        let have = conn.randr_get_screen_resources(root)?.reply()?;
        let (Some(&crtc), Some(&output)) = (have.crtcs.first(), have.outputs.first()) else {
            return Err(Lost::new("it has no output"));
        };
        let (width, height) = (to.0 as u16, to.1 as u16);
        let known = have
            .modes
            .iter()
            .find(|m| m.width == width && m.height == height);
        let mode = match known {
            Some(mode) => mode.id,
            None => {
                let name = format!("{MODE}{width}x{height}");
                let info = ModeInfo {
                    width,
                    height,
                    htotal: width,
                    vtotal: height,
                    dot_clock: (to.0 * to.1).saturating_mul(60),
                    name_len: name.len() as u16,
                    ..ModeInfo::default()
                };
                let mode = conn
                    .randr_create_mode(root, info, name.as_bytes())?
                    .reply()?
                    .mode;
                conn.randr_add_output_mode(output, mode)?.check()?;
                mode
            }
        };
        let set = |mode: u32, outputs: &[u32]| -> Result<(), Lost> {
            let set = conn
                .randr_set_crtc_config(
                    crtc,
                    x11rb::CURRENT_TIME,
                    have.config_timestamp,
                    0,
                    0,
                    mode,
                    randr::Rotation::ROTATE0,
                    outputs,
                )?
                .reply()?;
            if set.status == randr::SetConfig::SUCCESS {
                Ok(())
            } else {
                Err(Lost::new("it does not take the size"))
            }
        };
        // A screen cannot be smaller than what its output shows.
        set(0, &[])?;
        let millimetres = |pixels: u32| pixels * 254 / 960;
        conn.randr_set_screen_size(root, width, height, millimetres(to.0), millimetres(to.1))?
            .check()?;
        set(mode, &[output])?;
        // The modes of the sizes before are of no more use.
        let mut names = have.names.as_slice();
        for old in &have.modes {
            let (name, rest) = names.split_at(usize::from(old.name_len).min(names.len()));
            names = rest;
            if name.starts_with(MODE.as_bytes()) && old.id != mode {
                conn.randr_delete_output_mode(output, old.id)?;
                conn.randr_destroy_mode(old.id)?;
            }
        }
        Ok(())
    }

    /// Takes the parts of a redraw that is over.
    fn gather(&mut self) -> Result<(), Lost> {
        let Some(watching) = &mut self.watching else {
            return Ok(());
        };
        let conn = &self.screen.conn;
        // What changes from here on is told anew, so the picture taken after this misses nothing.
        conn.damage_subtract(watching.damage, x11rb::NONE, self.region)?;
        let parts = conn.xfixes_fetch_region(self.region)?.reply()?.rectangles;
        watching.redraw = None;
        watching.redraws += u64::from(!parts.is_empty());
        watching
            .rects
            .extend(parts.iter().filter_map(|part| on_screen(part, self.size)));
        if watching.rects.len() > MAX_RECTS {
            watching.rects = around(&watching.rects).into_iter().collect();
        }
        Ok(())
    }

    /// Has the X server write rows of the screen to the picture.
    fn take(&self, rows: &Range<usize>) -> Result<(), Lost> {
        let stride = self.size.0 as usize * PIXEL;
        self.screen
            .conn
            .shm_get_image(
                self.screen.root,
                0,
                rows.start as i16,
                self.size.0 as u16,
                rows.len() as u16,
                !0,
                ImageFormat::Z_PIXMAP.into(),
                self.picture.segment,
                (rows.start * stride) as u32,
            )?
            .reply()?;
        Ok(())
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
        if !rows.is_empty() {
            let taken = self.take(&rows);
            if taken.is_err() {
                // A program in the guest may have made the screen smaller a moment ago.
                let before = self.size;
                self.measure()?;
                if self.size != before {
                    return Ok(None);
                }
            }
            taken?;
        }
        let (Some(slots), Some(watching)) = (&mut self.slots, &mut self.watching) else {
            return Ok(None);
        };
        let stride = self.size.0 as usize * PIXEL;
        slots.changed(&rows);
        slots.write(slot, &self.picture.memory, stride, self.size.1 as usize);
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
        }))
    }
}

impl Device for Monitor {
    fn open(&mut self, open: &Open) -> Result<Result<ready::Description, String>, Lost> {
        self.slots = None;
        self.measure()?;
        let Some(memory) = &open.memory else {
            return Ok(Err("the monitor needs shared memory".into()));
        };
        let slots = match Slots::open(memory) {
            Ok(slots) => slots,
            Err(why) => return Ok(Err(why)),
        };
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
        if let Some(before) = self.watching.take() {
            self.screen.conn.damage_destroy(before.damage)?;
        }
        if on {
            let conn = &self.screen.conn;
            let damage = conn.generate_id()?;
            conn.damage_create(damage, self.screen.root, ReportLevel::BOUNDING_BOX)?
                .check()?;
            // A new one names the whole screen, which the first frame shows.
            conn.damage_subtract(damage, x11rb::NONE, x11rb::NONE)?;
            self.watching = Some(Watching {
                damage,
                redraw: None,
                rects: Vec::new(),
                redraws: 0,
                whole: true,
                answers: 0,
            });
        }
        self.screen.conn.flush()?;
        Ok(())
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
        if let Some(redraw) = self.watching.as_ref().and_then(|w| w.redraw) {
            let over = redraw.over();
            if now < over {
                return Ok((None, Some(over)));
            }
            self.gather()?;
        }
        Ok((self.frame()?, None))
    }

    fn event(&mut self, event: &ScreenEvent, now: Instant) -> Result<(), Lost> {
        match (event, &mut self.watching) {
            (ScreenEvent::DamageNotify(part), Some(watching)) if part.damage == watching.damage => {
                watching.redraw = Some(Redraw::with(watching.redraw, now));
                Ok(())
            }
            (ScreenEvent::RandrScreenChangeNotify(_), _) => self.measure(),
            _ => Ok(()),
        }
    }
}

#[cfg(test)]
mod tests {
    use x11rb::protocol::xproto::Rectangle;

    use super::*;

    #[test]
    fn parts_that_come_close_together_are_one_redraw_and_no_longer_than_its_bound() {
        let start = Instant::now();
        let at = |micros| start + Duration::from_micros(micros);
        let mut redraw = Redraw::with(None, start);
        assert_eq!(redraw.over(), at(1000));
        for part in [900, 1800, 2700, 3600] {
            assert!(redraw.over() > at(part), "the part at {part} us is of it");
            redraw = Redraw::with(Some(redraw), at(part));
            assert_eq!(redraw.over(), at(part + 1000));
        }
        redraw = Redraw::with(Some(redraw), at(4500));
        assert_eq!(redraw.over(), at(5000));
    }

    #[test]
    fn a_damaged_part_is_cut_at_the_screens_edges() {
        let part = |x, y, width, height| Rectangle {
            x,
            y,
            width,
            height,
        };
        let cut = on_screen(&part(-10, 90, 30, 30), (100, 100));
        assert_eq!(
            cut,
            Some(Rect {
                x: 0,
                y: 90,
                width: 20,
                height: 10
            })
        );
        assert_eq!(on_screen(&part(100, 0, 5, 5), (100, 100)), None);
        assert_eq!(on_screen(&part(-5, 0, 5, 5), (100, 100)), None);
    }
}
