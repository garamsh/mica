//! The pointer of an X screen, by XTest.

use x11rb::protocol::xproto::ConnectionExt as _;

use super::screen::{Screen, lost};
use crate::device::{Kind, Lost};
use crate::messages::pointer::Position;
use crate::pointer::{BUTTONS, Cursor, Way};

/// What X calls the `BUTTONS`.
const NUMBERS: [u8; BUTTONS.len()] = [1, 3, 2, 8, 9];

impl Way {
    /// X's wheel has a button for each way it turns.
    fn button(self) -> u8 {
        match self {
            Self::Up => 4,
            Self::Down => 5,
            Self::Left => 6,
            Self::Right => 7,
        }
    }
}

pub struct Pointer {
    screen: Screen,
}

impl Pointer {
    pub fn new(screen: Screen) -> Result<Self, Lost> {
        screen.needs(x11rb::protocol::xtest::X11_EXTENSION_NAME)?;
        // A driver before this one may have died with a button down.
        screen.let_go(Kind::Pointer)?;
        Ok(Self { screen })
    }
}

impl Cursor for Pointer {
    fn size(&mut self) -> Result<(u32, u32), Lost> {
        self.screen.size()
    }

    fn position(&mut self) -> Result<Position, Lost> {
        let at = self.screen.conn.query_pointer(self.screen.root)?.reply()?;
        Ok(Position {
            x: u32::try_from(at.root_x).unwrap_or(0),
            y: u32::try_from(at.root_y).unwrap_or(0),
        })
    }

    fn go(&mut self, to: &Position) -> Result<(), Lost> {
        let at = |to: u32| i16::try_from(to).map_err(|_| lost("it is larger than X allows"));
        self.screen.move_to(at(to.x)?, at(to.y)?)
    }

    fn button(&mut self, code: u32, down: bool) -> Result<(), Lost> {
        let button = BUTTONS
            .iter()
            .zip(NUMBERS)
            .find(|(known, _)| **known == code);
        match button {
            Some((_, number)) => self.screen.button(number, down),
            None => Ok(()),
        }
    }

    fn turn(&mut self, way: Way) -> Result<(), Lost> {
        self.screen.button(way.button(), true)?;
        self.screen.button(way.button(), false)
    }

    fn sync(&mut self) -> Result<(), Lost> {
        self.screen.sync()
    }
}
