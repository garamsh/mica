//! The pointer of a compositor, by a virtual pointer.
//!
//! The compositor tells nobody where its pointer is or what is down in it, and holds down what a
//! virtual pointer that is gone pressed. So the driver keeps both in a file, for its guard and for the
//! driver after it.

use std::fs;
use std::path::PathBuf;

use wayland_client::delegate_noop;
use wayland_client::protocol::wl_output::{self, WlOutput};
use wayland_client::protocol::wl_pointer::{Axis, AxisSource, ButtonState};
use wayland_client::protocol::wl_seat::WlSeat;
use wayland_client::{Connection, Dispatch, QueueHandle, WEnum};
use wayland_protocols_wlr::virtual_pointer::v1::client::zwlr_virtual_pointer_manager_v1::ZwlrVirtualPointerManagerV1;
use wayland_protocols_wlr::virtual_pointer::v1::client::zwlr_virtual_pointer_v1::ZwlrVirtualPointerV1;

use super::screen::{Screen, ignore_the_registry, lost};
use crate::device::{Lost, monotonic_ns};
use crate::messages::pointer::Position;
use crate::pointer::{Cursor, Way};

/// How far a notch of a wheel turns, as compositors tell it of a mouse.
const NOTCH: f64 = 15.0;

/// The size of the output, and whether it is another since the pointer was placed.
#[derive(Default)]
pub struct Output {
    size: (u32, u32),
    changed: bool,
}

ignore_the_registry!(Output);
delegate_noop!(Output: ignore WlSeat);
delegate_noop!(Output: ZwlrVirtualPointerManagerV1);
delegate_noop!(Output: ZwlrVirtualPointerV1);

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
            ..
        } = event
            && flags.contains(wl_output::Mode::Current)
        {
            output.size = (width.unsigned_abs(), height.unsigned_abs());
            output.changed = true;
        }
    }
}

/// Where the pointer is and what is down in it.
#[derive(Debug, Default, PartialEq)]
struct Kept {
    at: Option<(u32, u32)>,
    down: Vec<u32>,
}

impl Kept {
    fn read(text: &str) -> Self {
        let mut lines = text.lines().map(|line| {
            line.split(' ')
                .filter_map(|number| number.parse().ok())
                .collect::<Vec<u32>>()
        });
        let at = match lines.next().as_deref() {
            Some([x, y]) => Some((*x, *y)),
            _ => None,
        };
        Self {
            at,
            down: lines.next().unwrap_or_default(),
        }
    }

    fn text(&self) -> String {
        let (x, y) = self.at.unwrap_or_default();
        let down: Vec<_> = self.down.iter().map(u32::to_string).collect();
        format!("{x} {y}\n{}\n", down.join(" "))
    }
}

pub struct Pointer {
    screen: Screen<Output>,
    output: Output,
    device: ZwlrVirtualPointerV1,
    kept: Kept,
    file: PathBuf,
}

/// The file of the compositor's pointer, beside its socket.
fn file() -> Result<PathBuf, Lost> {
    let directory =
        std::env::var_os("XDG_RUNTIME_DIR").ok_or_else(|| lost("XDG_RUNTIME_DIR is not set"))?;
    let display = PathBuf::from(std::env::var_os("WAYLAND_DISPLAY").unwrap_or_default());
    let mut name = std::ffi::OsString::from("mica-pointer-");
    name.push(display.file_name().unwrap_or_default());
    Ok(PathBuf::from(directory).join(name))
}

impl Pointer {
    /// The pointer with nothing down in it, where a driver before this one left it.
    pub fn new(mut screen: Screen<Output>) -> Result<Self, Lost> {
        let requests = screen.requests();
        let seat: WlSeat = screen.bind(1..=1)?;
        let shown: WlOutput = screen.bind(1..=1)?;
        let manager: ZwlrVirtualPointerManagerV1 = screen.bind(2..=2)?;
        let device =
            manager.create_virtual_pointer_with_output(Some(&seat), Some(&shown), &requests, ());
        let mut output = Output::default();
        screen.sync(&mut output)?;
        let file = file()?;
        let kept = match fs::read_to_string(&file) {
            Ok(text) => Kept::read(&text),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => Kept::default(),
            Err(e) => return Err(lost(format_args!("read {}: {e}", file.display()))),
        };
        let mut pointer = Self {
            screen,
            output,
            device,
            kept,
            file,
        };
        for code in std::mem::take(&mut pointer.kept.down) {
            pointer.press(code, false);
        }
        let (width, height) = pointer.output.size;
        let (x, y) = pointer.kept.at.unwrap_or((width / 2, height / 2));
        pointer.place(x, y)?;
        pointer.sync()?;
        Ok(pointer)
    }

    /// Writes what is kept so that a driver that dies leaves the file before or the file after.
    fn keep(&self) -> Result<(), Lost> {
        let new = self.file.with_extension("new");
        fs::write(&new, self.kept.text())
            .and_then(|()| fs::rename(&new, &self.file))
            .map_err(|e| lost(format_args!("write {}: {e}", self.file.display())))
    }

    fn place(&mut self, x: u32, y: u32) -> Result<(), Lost> {
        let (width, height) = self.output.size;
        let (x, y) = (
            x.min(width.saturating_sub(1)),
            y.min(height.saturating_sub(1)),
        );
        // The middle of the pixel, which no rounding takes to the one beside it.
        self.device
            .motion_absolute(milliseconds(), 2 * x + 1, 2 * y + 1, 2 * width, 2 * height);
        self.device.frame();
        self.output.changed = false;
        self.kept.at = Some((x, y));
        self.keep()
    }

    fn press(&self, code: u32, down: bool) {
        let state = if down {
            ButtonState::Pressed
        } else {
            ButtonState::Released
        };
        self.device.button(milliseconds(), code, state);
        self.device.frame();
    }

    /// Places the pointer again when the output has another size, which compositors take it along to
    /// each in its own way.
    fn follow(&mut self) -> Result<(), Lost> {
        self.screen.take(&mut self.output)?;
        match self.kept.at {
            Some((x, y)) if self.output.changed => self.place(x, y),
            _ => Ok(()),
        }
    }
}

/// The time of an event, whose zero is nobody's matter.
pub fn milliseconds() -> u32 {
    (monotonic_ns() / 1_000_000) as u32
}

impl Cursor for Pointer {
    fn size(&mut self) -> Result<(u32, u32), Lost> {
        self.follow()?;
        Ok(self.output.size)
    }

    fn position(&mut self) -> Result<Position, Lost> {
        self.sync()?;
        let (x, y) = self.kept.at.unwrap_or_default();
        Ok(Position { x, y })
    }

    fn go(&mut self, to: &Position) -> Result<(), Lost> {
        self.place(to.x, to.y)
    }

    fn button(&mut self, code: u32, down: bool) -> Result<(), Lost> {
        self.kept.down.retain(|held| *held != code);
        if down {
            self.kept.down.push(code);
            // Kept first, so that nothing goes down that nobody knows to let go.
            self.keep()?;
            self.press(code, true);
            return Ok(());
        }
        self.press(code, false);
        // And released first, for the same reason.
        self.sync()?;
        self.keep()
    }

    fn turn(&mut self, way: Way) -> Result<(), Lost> {
        let (axis, notches) = match way {
            Way::Up => (Axis::VerticalScroll, -1),
            Way::Down => (Axis::VerticalScroll, 1),
            Way::Left => (Axis::HorizontalScroll, -1),
            Way::Right => (Axis::HorizontalScroll, 1),
        };
        self.device.axis_source(AxisSource::Wheel);
        self.device
            .axis_discrete(milliseconds(), axis, NOTCH * f64::from(notches), notches);
        self.device.frame();
        Ok(())
    }

    fn sync(&mut self) -> Result<(), Lost> {
        self.screen.sync(&mut self.output)?;
        self.follow()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn what_is_kept_is_read_again_and_a_broken_file_says_nothing() {
        for kept in [
            Kept {
                at: Some((12, 700)),
                down: vec![272, 274],
            },
            Kept {
                at: Some((0, 0)),
                down: Vec::new(),
            },
        ] {
            assert_eq!(Kept::read(&kept.text()), kept);
        }
        assert_eq!(Kept::read("7"), Kept::default());
        assert_eq!(Kept::read(""), Kept::default());
    }
}
