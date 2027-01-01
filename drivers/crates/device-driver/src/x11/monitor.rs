//! The picture of an X screen, taken when XDamage says it changed.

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

use super::screen::{Screen, lost};
use crate::device::{Lost, monotonic_ns};
use crate::memory::Memory;
use crate::messages::monitor::Rect;
use crate::monitor::{Changes, MAX_SIDE, PIXEL, Picture, bytes};

/// The parts of one redraw come one after another. A frame waits until none came for `QUIET`, and no
/// longer than `LONGEST` after the first.
const QUIET: Duration = Duration::from_millis(1);
const LONGEST: Duration = Duration::from_millis(5);

/// What the names of the modes this driver makes begin with.
const MODE: &str = "mica-";

/// The memory the X server writes the picture to.
struct Segment {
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

/// What is on while the picture is watched.
struct Watching {
    damage: Damage,
    redraw: Option<Redraw>,
}

pub struct Monitor {
    screen: Screen,
    region: Region,
    size: (u32, u32),
    largest: (u32, u32),
    shared: Segment,
    watching: Option<Watching>,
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

fn shared(screen: &Screen, bytes: usize) -> Result<Segment, Lost> {
    let failed = |e: std::io::Error| lost(format_args!("memory for the picture: {e}"));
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
    Ok(Segment {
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
            .ok_or_else(|| lost("it has no root window"))?;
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
            return Err(lost("its pixels are not four bytes, blue first"));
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
        let shared = shared(&screen, bytes(size))?;
        Ok(Self {
            region,
            size,
            largest,
            shared,
            watching: None,
            screen,
        })
    }

    /// Gives the screen's one output a mode of the size.
    fn set_mode(&self, to: (u32, u32)) -> Result<(), Lost> {
        let (conn, root) = (&self.screen.conn, self.screen.root);
        let have = conn.randr_get_screen_resources(root)?.reply()?;
        let (Some(&crtc), Some(&output)) = (have.crtcs.first(), have.outputs.first()) else {
            return Err(lost("it has no output"));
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
                Err(lost("it does not take the size"))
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

    /// Has the X server write rows of the screen to the shared memory.
    fn copy(&self, rows: &Range<usize>) -> Result<(), Lost> {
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
                self.shared.segment,
                (rows.start * stride) as u32,
            )?
            .reply()?;
        Ok(())
    }
}

impl Picture for Monitor {
    fn size(&self) -> (u32, u32) {
        self.size
    }

    fn measure(&mut self) -> Result<(), Lost> {
        let size = self.screen.size()?;
        self.size = size;
        if bytes(size) > self.shared.bytes {
            self.screen.conn.shm_detach(self.shared.segment)?;
            self.shared = shared(&self.screen, bytes(size))?;
        }
        Ok(())
    }

    fn largest(&self, _: usize) -> (u32, u32) {
        self.largest
    }

    fn resize(&mut self, to: (u32, u32)) -> Result<(), Lost> {
        self.set_mode(to)?;
        self.measure()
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
            });
        }
        self.screen.conn.flush()?;
        Ok(())
    }

    fn changes(&mut self, now: Instant) -> Result<Changes, Lost> {
        let Some((watching, redraw)) = self.watching.as_mut().and_then(|w| {
            let redraw = w.redraw?;
            Some((w, redraw))
        }) else {
            return Ok(Changes::default());
        };
        let over = redraw.over();
        if now < over {
            return Ok(Changes {
                again: Some(over),
                ..Changes::default()
            });
        }
        let conn = &self.screen.conn;
        // What changes from here on is told anew, so the picture taken after this misses nothing.
        conn.damage_subtract(watching.damage, x11rb::NONE, self.region)?;
        let parts = conn.xfixes_fetch_region(self.region)?.reply()?.rectangles;
        watching.redraw = None;
        Ok(Changes {
            redraws: u64::from(!parts.is_empty()),
            parts: parts
                .iter()
                .filter_map(|part| on_screen(part, self.size))
                .collect(),
            again: None,
        })
    }

    fn take(&mut self, rows: &Range<usize>) -> Result<Option<u64>, Lost> {
        if rows.is_empty() {
            return Ok(Some(monotonic_ns()));
        }
        let copied = self.copy(rows);
        if copied.is_err() {
            // A program in the guest may have made the screen smaller a moment ago.
            let before = self.size;
            self.measure()?;
            if self.size != before {
                return Ok(None);
            }
        }
        copied.map(|()| Some(monotonic_ns()))
    }

    fn memory(&self) -> &Memory {
        &self.shared.memory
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
