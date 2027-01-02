//! The picture of a compositor's output, by screen copies that wait until something changes.

use std::ops::Range;
use std::os::fd::AsFd;
use std::time::{Duration, Instant};

use wayland_client::protocol::wl_buffer::WlBuffer;
use wayland_client::protocol::wl_output::{self, WlOutput};
use wayland_client::protocol::wl_shm::{Format, WlShm};
use wayland_client::protocol::wl_shm_pool::WlShmPool;
use wayland_client::{
    Connection, Dispatch, QueueHandle, WEnum, delegate_noop, event_created_child,
};
use wayland_protocols_wlr::output_management::v1::client::zwlr_output_configuration_head_v1::ZwlrOutputConfigurationHeadV1;
use wayland_protocols_wlr::output_management::v1::client::zwlr_output_configuration_v1::{
    self, ZwlrOutputConfigurationV1,
};
use wayland_protocols_wlr::output_management::v1::client::zwlr_output_head_v1::{
    self, ZwlrOutputHeadV1,
};
use wayland_protocols_wlr::output_management::v1::client::zwlr_output_manager_v1::{
    self, ZwlrOutputManagerV1,
};
use wayland_protocols_wlr::output_management::v1::client::zwlr_output_mode_v1::ZwlrOutputModeV1;
use wayland_protocols_wlr::screencopy::v1::client::zwlr_screencopy_frame_v1::{
    self, Flags, ZwlrScreencopyFrameV1,
};
use wayland_protocols_wlr::screencopy::v1::client::zwlr_screencopy_manager_v1::ZwlrScreencopyManagerV1;

use super::screen::{Screen, ignore_the_registry, lost, memory};
use crate::device::Lost;
use crate::memory::Memory;
use crate::messages::monitor::Rect;
use crate::monitor::{Changes, PIXEL, Picture, bytes};

/// How long after a copy that failed the next is asked for.
const RETRY: Duration = Duration::from_millis(10);
/// How often a size is asked for when another program changes the output meanwhile.
const TRIES: usize = 10;

/// What became of a size that was asked for.
#[derive(Clone, Copy, PartialEq)]
enum Configured {
    Yes,
    No,
    /// The output changed meanwhile.
    Outdated,
}

/// How far a copy is.
#[derive(Clone, Copy, PartialEq)]
enum Copied {
    /// The compositor has not said what memory it needs.
    Asked,
    /// It needs memory for a picture of this size.
    Needs((u32, u32)),
    /// It waits for a change of the output, or is being written.
    Waits,
    /// It is written, and was on the output at this time of the monotonic clock.
    Done(u64),
    /// The output changed meanwhile.
    Failed,
}

struct Copy {
    frame: ZwlrScreencopyFrameV1,
    far: Copied,
    /// What changed since the copy before.
    damage: Vec<Rect>,
}

impl Drop for Copy {
    fn drop(&mut self) {
        self.frame.destroy();
    }
}

/// What the compositor said.
#[derive(Default)]
pub struct Output {
    size: (u32, u32),
    refresh: i32,
    heads: Vec<ZwlrOutputHeadV1>,
    /// Names the state of the outputs that a new size is for.
    serial: u32,
    configured: Option<Configured>,
    copy: Option<Copy>,
    /// Why no copy of the output is of use.
    unfit: Option<Lost>,
}

ignore_the_registry!(Output);
delegate_noop!(Output: ignore WlBuffer);
delegate_noop!(Output: ignore WlShm);
delegate_noop!(Output: WlShmPool);
delegate_noop!(Output: ZwlrScreencopyManagerV1);
delegate_noop!(Output: ZwlrOutputConfigurationHeadV1);
delegate_noop!(Output: ignore ZwlrOutputModeV1);

impl Dispatch<WlOutput, ()> for Output {
    fn event(
        output: &mut Self,
        _: &WlOutput,
        event: wl_output::Event,
        (): &(),
        _: &Connection,
        _: &QueueHandle<Self>,
    ) {
        if let wl_output::Event::Mode {
            flags: WEnum::Value(flags),
            width,
            height,
            refresh,
        } = event
            && flags.contains(wl_output::Mode::Current)
        {
            output.size = (width.unsigned_abs(), height.unsigned_abs());
            output.refresh = refresh;
        }
    }
}

impl Dispatch<ZwlrOutputManagerV1, ()> for Output {
    fn event(
        output: &mut Self,
        _: &ZwlrOutputManagerV1,
        event: zwlr_output_manager_v1::Event,
        (): &(),
        _: &Connection,
        _: &QueueHandle<Self>,
    ) {
        match event {
            zwlr_output_manager_v1::Event::Head { head } => output.heads.push(head),
            zwlr_output_manager_v1::Event::Done { serial } => output.serial = serial,
            _ => {}
        }
    }

    event_created_child!(Output, ZwlrOutputManagerV1, [
        zwlr_output_manager_v1::EVT_HEAD_OPCODE => (ZwlrOutputHeadV1, ()),
    ]);
}

impl Dispatch<ZwlrOutputHeadV1, ()> for Output {
    fn event(
        output: &mut Self,
        head: &ZwlrOutputHeadV1,
        event: zwlr_output_head_v1::Event,
        (): &(),
        _: &Connection,
        _: &QueueHandle<Self>,
    ) {
        if let zwlr_output_head_v1::Event::Finished = event {
            output.heads.retain(|known| known != head);
        }
    }

    event_created_child!(Output, ZwlrOutputHeadV1, [
        zwlr_output_head_v1::EVT_MODE_OPCODE => (ZwlrOutputModeV1, ()),
    ]);
}

impl Dispatch<ZwlrOutputConfigurationV1, ()> for Output {
    fn event(
        output: &mut Self,
        _: &ZwlrOutputConfigurationV1,
        event: zwlr_output_configuration_v1::Event,
        (): &(),
        _: &Connection,
        _: &QueueHandle<Self>,
    ) {
        output.configured = match event {
            zwlr_output_configuration_v1::Event::Succeeded => Some(Configured::Yes),
            zwlr_output_configuration_v1::Event::Failed => Some(Configured::No),
            zwlr_output_configuration_v1::Event::Cancelled => Some(Configured::Outdated),
            _ => None,
        };
    }
}

impl Dispatch<ZwlrScreencopyFrameV1, ()> for Output {
    fn event(
        output: &mut Self,
        frame: &ZwlrScreencopyFrameV1,
        event: zwlr_screencopy_frame_v1::Event,
        (): &(),
        _: &Connection,
        _: &QueueHandle<Self>,
    ) {
        // An event of a copy that was given up may still have been on its way.
        let Some(copy) = output.copy.as_mut().filter(|copy| copy.frame == *frame) else {
            return;
        };
        match event {
            zwlr_screencopy_frame_v1::Event::Buffer {
                format,
                width,
                height,
                stride,
            } => {
                // What the alpha of a format without transparency holds is nobody's matter.
                let blue_first =
                    matches!(format, WEnum::Value(Format::Xrgb8888 | Format::Argb8888));
                if !blue_first || stride as usize != width as usize * PIXEL {
                    output.unfit = Some(lost(
                        "its pixels are not four bytes, blue first, in rows with nothing between",
                    ));
                }
                copy.far = Copied::Needs((width, height));
            }
            zwlr_screencopy_frame_v1::Event::Flags { flags } => {
                if matches!(flags, WEnum::Value(flags) if flags.contains(Flags::YInvert)) {
                    output.unfit = Some(lost("its picture is upside down"));
                }
            }
            zwlr_screencopy_frame_v1::Event::Damage {
                x,
                y,
                width,
                height,
            } => copy.damage.push(Rect {
                x,
                y,
                width,
                height,
            }),
            zwlr_screencopy_frame_v1::Event::Ready {
                tv_sec_hi,
                tv_sec_lo,
                tv_nsec,
            } => {
                let seconds = u64::from(tv_sec_hi) << 32 | u64::from(tv_sec_lo);
                copy.far = Copied::Done(seconds * 1_000_000_000 + u64::from(tv_nsec));
            }
            zwlr_screencopy_frame_v1::Event::Failed => copy.far = Copied::Failed,
            _ => {}
        }
    }
}

/// Memory for one picture, which the compositor writes to.
struct Buffer {
    memory: Memory,
    buffer: WlBuffer,
}

impl Drop for Buffer {
    fn drop(&mut self) {
        self.buffer.destroy();
    }
}

/// The latest picture, and the memory for the one after it. The compositor writes to one while the
/// host's slots are filled from the other.
struct Pictures {
    size: (u32, u32),
    latest: Buffer,
    next: Buffer,
    /// When the latest was on the output. None when there is no picture yet.
    at: Option<u64>,
}

pub struct Monitor {
    screen: Screen<Output>,
    output: Output,
    shown: WlOutput,
    outputs: ZwlrOutputManagerV1,
    copies: ZwlrScreencopyManagerV1,
    shm: WlShm,
    pictures: Pictures,
    watching: bool,
    /// When a copy is asked for after one that failed.
    retry: Option<Instant>,
}

fn buffer(shm: &WlShm, size: (u32, u32), requests: &QueueHandle<Output>) -> Result<Buffer, Lost> {
    let failed = |e| lost(format_args!("memory for the picture: {e}"));
    let side = |side: u32| i32::try_from(side).map_err(|_| lost("it is larger than a picture is"));
    let length = i32::try_from(bytes(size)).map_err(|_| lost("it is larger than a picture is"))?;
    let file = memory("mica-monitor", bytes(size)).map_err(failed)?;
    let memory = Memory::map(&file, bytes(size)).map_err(failed)?;
    let (width, height) = (side(size.0)?, side(size.1)?);
    let pool = shm.create_pool(file.as_fd(), length, requests, ());
    let stride = width * PIXEL as i32;
    let buffer = pool.create_buffer(0, width, height, stride, Format::Xrgb8888, requests, ());
    pool.destroy();
    Ok(Buffer { memory, buffer })
}

fn pictures(
    shm: &WlShm,
    size: (u32, u32),
    requests: &QueueHandle<Output>,
) -> Result<Pictures, Lost> {
    Ok(Pictures {
        size,
        latest: buffer(shm, size, requests)?,
        next: buffer(shm, size, requests)?,
        at: None,
    })
}

/// The largest screen of sixteen to nine that has room in `slot_bytes`.
fn widescreen(slot_bytes: usize) -> (u32, u32) {
    let unit = (slot_bytes / PIXEL / (16 * 9)).isqrt() as u32;
    (16 * unit, 9 * unit)
}

impl Monitor {
    pub fn new(mut screen: Screen<Output>) -> Result<Self, Lost> {
        let shown: WlOutput = screen.bind(1..=1)?;
        let shm: WlShm = screen.bind(1..=1)?;
        let copies: ZwlrScreencopyManagerV1 = screen.bind(3..=3)?;
        let outputs: ZwlrOutputManagerV1 = screen.bind(1..=1)?;
        let mut output = Output::default();
        screen.sync(&mut output)?;
        if output.heads.len() != 1 {
            return Err(lost(format_args!(
                "it has {} outputs, and the monitor is of one",
                output.heads.len()
            )));
        }
        let pictures = pictures(&shm, output.size, &screen.requests())?;
        Ok(Self {
            screen,
            output,
            shown,
            outputs,
            copies,
            shm,
            pictures,
            watching: false,
            retry: None,
        })
    }

    /// Asks for a copy without the pointer, which is the client's to draw.
    fn ask(&mut self) {
        let frame = self
            .copies
            .capture_output(0, &self.shown, &self.screen.requests(), ());
        self.output.copy = Some(Copy {
            frame,
            far: Copied::Asked,
            damage: Vec::new(),
        });
        self.retry = None;
    }

    /// Gives the copy that was asked for its memory.
    fn give(&mut self, size: (u32, u32)) -> Result<(), Lost> {
        if size != self.pictures.size {
            self.pictures = pictures(&self.shm, size, &self.screen.requests())?;
        }
        if let Some(copy) = &mut self.output.copy {
            let next = &self.pictures.next.buffer;
            if self.pictures.at.is_some() {
                copy.frame.copy_with_damage(next);
            } else {
                copy.frame.copy(next);
            }
            copy.far = Copied::Waits;
        }
        Ok(())
    }

    /// Makes the copy that is done the latest picture, and answers what changed with it. A
    /// compositor also redraws for its pointer, which no copy shows, and tells of one part that holds
    /// all, so what the copy before shows too is left out.
    fn turn(&mut self, at: u64) -> Vec<Rect> {
        let pictures = &mut self.pictures;
        let (width, height) = pictures.size;
        let damage = match self.output.copy.take() {
            Some(mut copy) => std::mem::take(&mut copy.damage),
            None => Vec::new(),
        };
        let parts: Vec<_> = if pictures.at.is_some() {
            damage
                .iter()
                .filter_map(|part| {
                    pictures
                        .next
                        .memory
                        .changed(&pictures.latest.memory, pictures.size, part)
                })
                .collect()
        } else {
            vec![Rect {
                x: 0,
                y: 0,
                width,
                height,
            }]
        };
        if !parts.is_empty() {
            std::mem::swap(&mut pictures.latest, &mut pictures.next);
            pictures.at = Some(at);
        }
        parts
    }
}

impl Picture for Monitor {
    fn size(&self) -> (u32, u32) {
        self.output.size
    }

    fn measure(&mut self) -> Result<(), Lost> {
        self.screen.sync(&mut self.output)
    }

    fn largest(&self, slot_bytes: usize) -> (u32, u32) {
        let largest = widescreen(slot_bytes);
        let size = self.output.size;
        // An output takes any size, so the slots alone bound it.
        if size.0 <= largest.0 && size.1 <= largest.1 {
            largest
        } else {
            size
        }
    }

    fn resize(&mut self, to: (u32, u32)) -> Result<(), Lost> {
        let side = |side: u32| i32::try_from(side).unwrap_or(i32::MAX);
        for _ in 0..TRIES {
            let [head] = self.output.heads.as_slice() else {
                return Err(lost("its output is gone"));
            };
            let requests = self.screen.requests();
            let new = self
                .outputs
                .create_configuration(self.output.serial, &requests, ());
            new.enable_head(head, &requests, ()).set_custom_mode(
                side(to.0),
                side(to.1),
                self.output.refresh,
            );
            self.output.configured = None;
            new.apply();
            while self.output.configured.is_none() {
                self.screen.sync(&mut self.output)?;
            }
            new.destroy();
            // The size is told after what became of it, and the output's new state too.
            self.screen.sync(&mut self.output)?;
            match self.output.configured {
                Some(Configured::Yes) if self.output.size == to => return Ok(()),
                Some(Configured::No) => return Err(lost("it does not take the size")),
                _ => {}
            }
        }
        Err(lost("its output does not stay as it is"))
    }

    fn watch(&mut self, on: bool) -> Result<(), Lost> {
        self.watching = on;
        self.output.copy = None;
        self.pictures.at = None;
        if on {
            self.ask();
        }
        self.screen.take(&mut self.output)
    }

    fn changes(&mut self, now: Instant) -> Result<Changes, Lost> {
        self.screen.take(&mut self.output)?;
        let mut changes = Changes::default();
        if !self.watching {
            return Ok(changes);
        }
        if let Some(why) = self.output.unfit.take() {
            return Err(why);
        }
        match self.output.copy.as_ref().map(|copy| copy.far) {
            Some(Copied::Needs(size)) => self.give(size)?,
            Some(Copied::Done(at)) => {
                changes.parts = self.turn(at);
                changes.redraws = u64::from(!changes.parts.is_empty());
                self.ask();
            }
            Some(Copied::Failed) => {
                self.output.copy = None;
                self.pictures.at = None;
                self.retry = Some(now + RETRY);
            }
            None if self.retry.is_none_or(|at| at <= now) => self.ask(),
            None | Some(Copied::Asked | Copied::Waits) => {}
        }
        changes.again = self.retry;
        self.screen.take(&mut self.output)?;
        Ok(changes)
    }

    fn take(&mut self, _: &Range<usize>) -> Result<Option<u64>, Lost> {
        // The whole of every picture is there already.
        Ok(self
            .pictures
            .at
            .filter(|_| self.pictures.size == self.output.size))
    }

    fn memory(&self) -> &Memory {
        &self.pictures.latest.memory
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_slot_for_a_usual_screen_has_room_for_that_screen() {
        assert_eq!(widescreen(1920 * 1080 * PIXEL), (1920, 1080));
        assert_eq!(widescreen(3840 * 2160 * PIXEL), (3840, 2160));
        assert_eq!(widescreen(1920 * 1080 * PIXEL - 1), (1904, 1071));
        assert_eq!(widescreen(0), (0, 0));
    }
}
