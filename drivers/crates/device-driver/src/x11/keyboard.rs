//! The keys of an X screen, by XTest.

use x11rb::connection::Connection;
use x11rb::protocol::Event as ScreenEvent;
use x11rb::protocol::xproto::{AtomEnum, ConnectionExt as _, KeyButMask, PropMode};
use x11rb::wrapper::ConnectionExt as _;

use super::screen::Screen;
use crate::device::{Kind, Lost};
use crate::keyboard::{Keys, Layout, Symbols, character, symbols};

/// Names the property of the root window that lists the keys the driver filled, so that the next
/// driver finds them again.
const FILLED: &[u8] = b"_MICA_KEYBOARD_FILLED";

pub struct Keyboard {
    screen: Screen,
    /// The property `FILLED` names.
    property: u32,
    filled: Vec<u8>,
}

impl Keyboard {
    pub fn new(screen: Screen) -> Result<Self, Lost> {
        screen.needs(x11rb::protocol::xtest::X11_EXTENSION_NAME)?;
        // A driver before this one may have died with a key down.
        screen.let_go(Kind::Keyboard)?;
        let conn = &screen.conn;
        let property = conn.intern_atom(false, FILLED)?.reply()?.atom;
        let filled = conn.get_property(false, screen.root, property, AtomEnum::CARDINAL, 0, 256)?;
        Ok(Self {
            property,
            filled: filled.reply()?.value,
            screen,
        })
    }
}

impl Keys for Keyboard {
    fn layout(&mut self) -> Result<(Layout, Vec<u8>), Lost> {
        let setup = self.screen.conn.setup();
        let (first, last) = (setup.min_keycode, setup.max_keycode);
        let keys = self
            .screen
            .conn
            .get_keyboard_mapping(first, last - first + 1)?;
        let modifiers = self.screen.conn.get_modifier_mapping()?.reply()?;
        let keys = keys.reply()?;
        let per = usize::from(keys.keysyms_per_keycode).max(1);
        let mut layout = Layout {
            first,
            keys: Vec::new(),
            modifiers: modifiers
                .keycodes
                .chunks(modifiers.keycodes.len().div_ceil(8).max(1))
                .map(|keys| keys.iter().copied().filter(|key| *key != 0).collect())
                .collect(),
        };
        let mut empty = Vec::new();
        for (key, all) in (first..=last).zip(keys.keysyms.chunks(per)) {
            let one = all.first().copied().unwrap_or(0);
            let two = all.get(1).copied().unwrap_or(0);
            // A letter alone stands for its two cases, and any other symbol for both levels.
            layout.keys.push(match (one, two) {
                (one, 0) => character(one).and_then(symbols).unwrap_or((one, one)),
                both => both,
            });
            if all.iter().all(|symbol| *symbol == 0) {
                empty.push(key);
            }
        }
        empty.extend(&self.filled);
        empty.sort_unstable();
        empty.dedup();
        Ok((layout, empty))
    }

    fn locks(&mut self) -> Result<(bool, bool), Lost> {
        let state = self
            .screen
            .conn
            .query_pointer(self.screen.root)?
            .reply()?
            .mask;
        Ok((
            state.contains(KeyButMask::SHIFT),
            state.contains(KeyButMask::LOCK),
        ))
    }

    fn fill(&mut self, key: u8, symbols: Symbols) -> Result<(), Lost> {
        let conn = &self.screen.conn;
        if !self.filled.contains(&key) {
            // Named first, so that a driver that dies here leaves no key that the next takes for the
            // layout's.
            conn.change_property8(
                PropMode::APPEND,
                self.screen.root,
                self.property,
                AtomEnum::CARDINAL,
                &[key],
            )?;
            self.filled.push(key);
        }
        conn.change_keyboard_mapping(1, key, 2, &[symbols.0, symbols.1])?
            .check()?;
        Ok(())
    }

    fn key(&mut self, key: u8, down: bool) -> Result<(), Lost> {
        self.screen.key(key, down)
    }

    fn sync(&mut self) -> Result<(), Lost> {
        self.screen.sync()
    }

    fn event(&mut self, event: &ScreenEvent) -> bool {
        matches!(event, ScreenEvent::MappingNotify(_))
    }
}
