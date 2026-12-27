//! The keyboard, by XTest. A character the layout does not write is entered with a key the layout
//! leaves empty, which is given the character first.

use std::time::{Duration, Instant};

use x11rb::connection::Connection;
use x11rb::protocol::Event as ScreenEvent;
use x11rb::protocol::xproto::{AtomEnum, ConnectionExt as _, KeyButMask, PropMode};
use x11rb::wrapper::ConnectionExt as _;

use crate::device::{Device, Kind, Observed, Step};
use crate::messages::driver::{Open, applied, driver_event, perform, ready};
use crate::messages::keyboard::{Applied, Description, State, action::Action};
use crate::screen::{Lost, Screen};

const MAX_TEXT: usize = 4096;
/// An X key is this much above the evdev code of the same place.
const EVDEV: u32 = 8;
/// The evdev code of the right Alt key, which many layouts use as AltGr.
const ALT_GR: u32 = 100;

const RETURN: u32 = 0xff0d;
const TAB: u32 = 0xff09;
/// Keysyms of the keypad's `*` to `9`, in the order of ASCII.
const KEYPAD: std::ops::RangeInclusive<u32> = 0xffaa..=0xffb9;

/// How long a key keeps its character after its use. A program looks a key's character up only when
/// it reads the event, so a key given another one too soon would write that instead.
const REUSE: Duration = Duration::from_millis(100);

/// Names the property of the root window that lists the keys the driver filled, so that the next
/// driver finds them again.
const FILLED: &[u8] = b"_MICA_KEYBOARD_FILLED";

/// The two characters of a key, without and with Shift, as keysyms.
type Symbols = (u32, u32);

fn symbol(c: char) -> Option<u32> {
    match c {
        '\n' | '\r' => Some(RETURN),
        '\t' => Some(TAB),
        ' '..='~' | '\u{a0}'..='\u{ff}' => Some(c.into()),
        c if c.is_control() => None,
        c => Some(0x0100_0000 | u32::from(c)),
    }
}

fn character(symbol: u32) -> Option<char> {
    match symbol {
        0x20..=0x7e | 0xa0..=0xff => char::from_u32(symbol),
        0x0100_0100..=0x0110_ffff => char::from_u32(symbol - 0x0100_0000),
        _ => None,
    }
}

fn single(mut chars: impl Iterator<Item = char>) -> Option<char> {
    chars.next().filter(|_| chars.next().is_none())
}

/// The key a character is given: both cases of a letter, so that Caps Lock does to it what it does to
/// any other, and else the same character twice.
fn symbols(c: char) -> Option<Symbols> {
    let own = symbol(c)?;
    let lower = single(c.to_lowercase()).and_then(symbol);
    let upper = single(c.to_uppercase()).and_then(symbol);
    Some(match (lower, upper) {
        (Some(lower), Some(upper)) if lower != upper && (own == lower || own == upper) => {
            (lower, upper)
        }
        _ => (own, own),
    })
}

fn is_letter(symbols: Symbols) -> bool {
    symbols.0 != symbols.1
        && character(symbols.0)
            .is_some_and(|lower| single(lower.to_uppercase()) == character(symbols.1))
}

/// What a key writes, by the core protocol's rules.
fn writes(symbols: Symbols, shift: bool, lock: bool) -> u32 {
    if shift != (lock && is_letter(symbols)) {
        symbols.1
    } else {
        symbols.0
    }
}

/// The layout, by key.
struct Layout {
    first: u8,
    keys: Vec<Symbols>,
    /// The keys that write nothing in any state.
    empty: Vec<u8>,
    /// The keys of each modifier: Shift, Lock, Control and Mod1 to Mod5.
    modifiers: Vec<Vec<u8>>,
}

impl Layout {
    fn read(screen: &Screen) -> Result<Self, Lost> {
        let setup = screen.conn.setup();
        let (first, last) = (setup.min_keycode, setup.max_keycode);
        let keys = screen.conn.get_keyboard_mapping(first, last - first + 1)?;
        let modifiers = screen.conn.get_modifier_mapping()?.reply()?;
        let keys = keys.reply()?;
        let per = usize::from(keys.keysyms_per_keycode).max(1);
        let mut layout = Self {
            first,
            keys: Vec::new(),
            empty: Vec::new(),
            modifiers: modifiers
                .keycodes
                .chunks(modifiers.keycodes.len().div_ceil(8).max(1))
                .map(|keys| keys.iter().copied().filter(|key| *key != 0).collect())
                .collect(),
        };
        for (key, all) in (first..=last).zip(keys.keysyms.chunks(per)) {
            let one = all.first().copied().unwrap_or(0);
            let two = all.get(1).copied().unwrap_or(0);
            // A letter alone stands for its two cases, and any other symbol for both levels.
            layout.keys.push(match (one, two) {
                (one, 0) => character(one).and_then(symbols).unwrap_or((one, one)),
                both => both,
            });
            if all.iter().all(|symbol| *symbol == 0) {
                layout.empty.push(key);
            }
        }
        Ok(layout)
    }

    fn of(&self, key: u8) -> Symbols {
        key.checked_sub(self.first)
            .and_then(|at| self.keys.get(usize::from(at)))
            .copied()
            .unwrap_or_default()
    }

    /// A key that writes `symbol` in one of the states of Shift, and that state.
    fn find(&self, symbol: u32, lock: bool, shifts: &[bool], held: &[Held]) -> Option<(u8, bool)> {
        self.keys
            .iter()
            .zip(self.first..=u8::MAX)
            .filter(|(_, key)| held.iter().all(|held| held.key != *key))
            .find_map(|(symbols, key)| {
                shifts
                    .iter()
                    .copied()
                    .find(|shift| writes(*symbols, *shift, lock) == symbol)
                    .map(|shift| (key, shift))
            })
    }

    /// The keys that change what others write or do, but for those that lock.
    fn modifies(&self, key: u8) -> bool {
        const LOCKS: [usize; 2] = [1, 4];
        self.modifiers
            .iter()
            .enumerate()
            .any(|(which, keys)| !LOCKS.contains(&which) && keys.contains(&key))
    }
}

struct Held {
    code: u32,
    key: u8,
}

/// A key the layout leaves empty.
struct Spare {
    key: u8,
    symbols: Option<Symbols>,
    used: Instant,
}

/// What it takes to enter a character.
enum Entry {
    Key(u8, bool),
    /// Every spare key was used a moment ago.
    Wait(Duration),
    Never,
}

pub struct Keyboard {
    screen: Screen,
    layout: Layout,
    /// The layout changed since it was read.
    stale: bool,
    filled: u32,
    held: Vec<Held>,
    spares: Vec<Spare>,
    /// Held keys that are up while text is entered.
    lifted: Vec<u8>,
    changed: bool,
}

impl Keyboard {
    pub fn new(screen: Screen) -> Result<Self, Lost> {
        screen.needs(x11rb::protocol::xtest::X11_EXTENSION_NAME)?;
        // A driver before this one may have died with a key down.
        screen.let_go(Kind::Keyboard)?;
        let filled = screen.conn.intern_atom(false, FILLED)?.reply()?.atom;
        let layout = Layout::read(&screen)?;
        let mut keys = screen
            .conn
            .get_property(false, screen.root, filled, AtomEnum::CARDINAL, 0, 256)?
            .reply()?
            .value;
        keys.extend(&layout.empty);
        keys.sort_unstable();
        keys.dedup();
        let now = Instant::now();
        let used = now.checked_sub(REUSE).unwrap_or(now);
        Ok(Self {
            screen,
            layout,
            stale: false,
            filled,
            held: Vec::new(),
            spares: keys
                .into_iter()
                .map(|key| Spare {
                    key,
                    symbols: None,
                    used,
                })
                .collect(),
            lifted: Vec::new(),
            changed: false,
        })
    }

    /// Shift and Caps Lock as they are now.
    fn modifiers(&self) -> Result<(bool, bool), Lost> {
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

    fn refresh(&mut self) -> Result<(), Lost> {
        if std::mem::take(&mut self.stale) {
            self.layout = Layout::read(&self.screen)?;
            for spare in &mut self.spares {
                spare.symbols = spare
                    .symbols
                    .filter(|symbols| self.layout.of(spare.key) == *symbols);
            }
        }
        Ok(())
    }

    /// Finds or fills a key for a character, for any state of Shift or for the one it is `shift`.
    fn entry(&mut self, c: char, lock: bool, shift: Option<bool>) -> Result<Entry, Lost> {
        let (Some(symbol), Some(symbols)) = (symbol(c), symbols(c)) else {
            return Ok(Entry::Never);
        };
        // Shift stays as it is, so the key writes the character with and without it.
        let symbols = shift.map_or(symbols, |_| (symbol, symbol));
        let shifts = shift.map_or(vec![false, true], |shift| vec![shift]);
        let now = Instant::now();
        if let Some((key, shift)) = self.layout.find(symbol, lock, &shifts, &self.held) {
            if let Some(spare) = self.spares.iter_mut().find(|spare| spare.key == key) {
                spare.used = now;
            }
            return Ok(Entry::Key(key, shift));
        }
        let held = &self.held;
        let Some(spare) = self
            .spares
            .iter_mut()
            .filter(|spare| held.iter().all(|held| held.key != spare.key))
            .min_by_key(|spare| spare.used)
        else {
            return Ok(Entry::Never);
        };
        let since = now.saturating_duration_since(spare.used);
        if since < REUSE {
            return Ok(Entry::Wait(REUSE - since));
        }
        let conn = &self.screen.conn;
        // Named first, so that a driver that dies here leaves no key that the next takes for the
        // layout's.
        conn.change_property8(
            PropMode::APPEND,
            self.screen.root,
            self.filled,
            AtomEnum::CARDINAL,
            if spare.symbols.is_none() {
                std::slice::from_ref(&spare.key)
            } else {
                &[]
            },
        )?;
        conn.change_keyboard_mapping(1, spare.key, 2, &[symbols.0, symbols.1])?
            .check()?;
        spare.symbols = Some(symbols);
        spare.used = now;
        let key = spare.key;
        if let Some(at) = self
            .layout
            .keys
            .get_mut(usize::from(key - self.layout.first))
        {
            *at = symbols;
        }
        let shift = writes(symbols, false, lock) != symbol;
        Ok(Entry::Key(key, shift))
    }

    /// Lets the held keys that `which` names go for as long as the action runs.
    fn lift(&mut self, which: impl Fn(&Layout, &Held) -> bool) -> Result<(), Lost> {
        for held in &self.held {
            if which(&self.layout, held) && !self.lifted.contains(&held.key) {
                self.screen.key(held.key, false)?;
                self.lifted.push(held.key);
            }
        }
        Ok(())
    }

    fn press(&mut self, code: u32, text: &str) -> Result<Result<(), String>, Lost> {
        let place = u8::try_from(code + EVDEV)
            .ok()
            .filter(|key| code != 0 && *key >= self.layout.first);
        let Some(place) = place else {
            return Ok(Err(format!("the keyboard has no key {code}")));
        };
        if self.held.iter().any(|held| held.code == code) {
            return Ok(Ok(()));
        }
        let mut key = place;
        if let Some(c) = single(text.chars()) {
            let (shift, lock) = self.modifiers()?;
            let place = self.layout.of(place);
            let keypad = |symbol: u32| KEYPAD.contains(&symbol) && symbol - 0xff80 == u32::from(c);
            let same = symbol(c) == Some(writes(place, shift, lock));
            if !same && !keypad(place.0) && !keypad(place.1) {
                // AltGr made the character under the client's layout, and is Alt under this one.
                self.lift(|_, held| held.code == ALT_GR)?;
                match self.entry(c, lock, Some(shift))? {
                    Entry::Key(other, _) => key = other,
                    Entry::Wait(_) | Entry::Never => {
                        return Ok(Err("no key is free for the text".into()));
                    }
                }
            }
        }
        self.screen.key(key, true)?;
        self.held.push(Held { code, key });
        Ok(Ok(()))
    }

    fn release(&mut self, code: u32) -> Result<(), Lost> {
        if let Some(at) = self.held.iter().position(|held| held.code == code) {
            let held = self.held.remove(at);
            self.screen.key(held.key, false)?;
            if let Some(spare) = self.spares.iter_mut().find(|spare| spare.key == held.key) {
                spare.used = Instant::now();
            }
        }
        Ok(())
    }

    /// Enters the next character of a text, from the byte `at`.
    fn enter(&mut self, text: &str, at: &mut usize) -> Result<Step, Lost> {
        if *at == 0 {
            if text.len() > MAX_TEXT {
                return Ok(Step::Failed(format!("the text is above {MAX_TEXT} bytes")));
            }
            if let Some(c) = text.chars().find(|c| symbol(*c).is_none()) {
                return Ok(Step::Failed(format!("no key writes {c:?}")));
            }
            self.lift(|layout, held| layout.modifies(held.key))?;
            self.screen.sync()?;
        }
        let applied = |at: usize| {
            applied::Applied::Keyboard(Applied {
                text_bytes: at as u32,
            })
        };
        let Some(c) = text.get(*at..).and_then(|rest| rest.chars().next()) else {
            return Ok(Step::Done(applied(*at)));
        };
        // A line that ends in both is one line.
        let second = c == '\n' && text[..*at].ends_with('\r');
        if !second {
            let (_, lock) = self.modifiers()?;
            let (key, shift) = match self.entry(c, lock, None)? {
                Entry::Key(key, shift) => (key, shift),
                Entry::Wait(wait) => return Ok(Step::More(applied(*at), wait)),
                Entry::Never => return Ok(Step::Failed(format!("no key is free for {c:?}"))),
            };
            let shift = match (
                shift,
                self.layout.modifiers.first().and_then(|keys| keys.first()),
            ) {
                (false, _) => None,
                (true, Some(shift)) => Some(*shift),
                (true, None) => return Ok(Step::Failed("the layout has no Shift".into())),
            };
            if let Some(shift) = shift {
                self.screen.key(shift, true)?;
            }
            self.screen.key(key, true)?;
            self.screen.key(key, false)?;
            if let Some(shift) = shift {
                self.screen.key(shift, false)?;
            }
        }
        *at += c.len_utf8();
        Ok(if *at == text.len() {
            Step::Done(applied(*at))
        } else {
            Step::More(applied(*at), Duration::ZERO)
        })
    }
}

impl Device for Keyboard {
    fn open(&mut self, _: &Open) -> Result<Result<ready::Description, String>, Lost> {
        self.changed = false;
        Ok(Ok(ready::Description::Keyboard(Description {
            max_text_bytes: MAX_TEXT as u32,
        })))
    }

    fn step(&mut self, action: &perform::Action, at: &mut usize) -> Result<Step, Lost> {
        let perform::Action::Keyboard(action) = action else {
            return Ok(Step::Failed("the keyboard does not take the action".into()));
        };
        self.refresh()?;
        let none = applied::Applied::Keyboard(Applied { text_bytes: 0 });
        let step = match &action.action {
            None => Step::Failed("the action is empty".into()),
            Some(Action::Type(typed)) => self.enter(&typed.text, at)?,
            Some(Action::Release(release)) => {
                self.release(release.code)?;
                Step::Done(none)
            }
            Some(Action::Press(press)) => match &press.key {
                None => Step::Failed("a key is required".into()),
                // No key writes more than one character, so nothing is held.
                Some(key) if key.text.chars().nth(1).is_some() => self.enter(&key.text, at)?,
                Some(key) => match self.press(key.code, &key.text)? {
                    Ok(()) => Step::Done(none),
                    Err(why) => Step::Failed(why),
                },
            },
        };
        self.changed |= matches!(step, Step::Done(_));
        // An end is said once the screen has done it.
        self.screen.sync()?;
        Ok(step)
    }

    fn settle(&mut self) -> Result<(), Lost> {
        for key in std::mem::take(&mut self.lifted) {
            if self.held.iter().any(|held| held.key == key) {
                self.screen.key(key, true)?;
            }
        }
        self.screen.conn.flush()?;
        Ok(())
    }

    fn neutral(&mut self) -> Result<(), Lost> {
        self.lifted.clear();
        for held in std::mem::take(&mut self.held) {
            self.screen.key(held.key, false)?;
        }
        self.screen.sync()
    }

    fn holds(&self) -> bool {
        !self.held.is_empty()
    }

    fn observe(&mut self, _: Instant) -> Result<(Option<Observed>, Option<Instant>), Lost> {
        if !std::mem::take(&mut self.changed) {
            return Ok((None, None));
        }
        let held = self.held.iter().map(|held| held.code).collect();
        let event = driver_event::Event::Keyboard(State { held });
        Ok((Some(Observed { event, answers: 0 }), None))
    }

    fn event(&mut self, event: &ScreenEvent, _: Instant) -> Result<(), Lost> {
        self.stale |= matches!(event, ScreenEvent::MappingNotify(_));
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_letter_has_both_cases_and_another_character_none() {
        assert_eq!(symbols('q'), Some((0x71, 0x51)));
        assert_eq!(symbols('Q'), Some((0x71, 0x51)));
        assert_eq!(symbols('Ж'), Some((0x0100_0436, 0x0100_0416)));
        assert_eq!(symbols('한'), Some((0x0100_d55c, 0x0100_d55c)));
        // Its capital is two letters.
        assert_eq!(symbols('ß'), Some((0xdf, 0xdf)));
        assert_eq!(symbols('\u{7}'), None);
    }

    #[test]
    fn caps_lock_changes_letters_alone() {
        let (letter, digit) = ((0x61, 0x41), (0x31, 0x21));
        assert_eq!(writes(letter, false, true), 0x41);
        assert_eq!(writes(letter, true, true), 0x61);
        assert_eq!(writes(digit, false, true), 0x31);
        assert_eq!(writes(digit, true, true), 0x21);
        assert_eq!(writes(letter, true, false), 0x41);
    }
}
