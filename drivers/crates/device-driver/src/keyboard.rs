//! The keyboard: how what a client enters becomes keys of the screen's layout, whichever server the
//! screen has. A character the layout does not write is entered with a key the layout leaves empty,
//! which is given the character first.

use std::time::{Duration, Instant};

use x11rb::protocol::Event as ScreenEvent;

use crate::device::{Device, Lost, Observed, Step};
use crate::messages::driver::{Open, applied, driver_event, perform, ready};
use crate::messages::keyboard::{Applied, Description, State, action::Action};

const MAX_TEXT: usize = 4096;
/// A key of a layout is this much above the evdev code of the same place, in X and in Wayland's xkb.
pub const EVDEV: u8 = 8;
/// The evdev code of the right Alt key, which many layouts use as AltGr.
const ALT_GR: u32 = 100;

pub const RETURN: u32 = 0xff0d;
pub const TAB: u32 = 0xff09;
/// Keysyms of the keypad's `*` to `9`, in the order of ASCII.
const KEYPAD: std::ops::RangeInclusive<u32> = 0xffaa..=0xffb9;

/// How long a key keeps its character after its use. A program on an X screen looks a key's character up only when
/// it reads the event, so a key given another one too soon would write that instead.
const REUSE: Duration = Duration::from_millis(100);

/// The two characters of a key, without and with Shift, as keysyms.
pub type Symbols = (u32, u32);

fn symbol(c: char) -> Option<u32> {
    match c {
        '\n' | '\r' => Some(RETURN),
        '\t' => Some(TAB),
        ' '..='~' | '\u{a0}'..='\u{ff}' => Some(c.into()),
        c if c.is_control() => None,
        c => Some(0x0100_0000 | u32::from(c)),
    }
}

pub fn character(symbol: u32) -> Option<char> {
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
pub fn symbols(c: char) -> Option<Symbols> {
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

pub fn is_letter(symbols: Symbols) -> bool {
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
pub struct Layout {
    /// The key that `keys` begin with.
    pub first: u8,
    pub keys: Vec<Symbols>,
    /// The keys of each modifier: Shift, Lock, Control and Mod1 to Mod5.
    pub modifiers: Vec<Vec<u8>>,
}

/// The keys of a screen, as its server takes them. What was asked is done in its order.
pub trait Keys {
    /// The layout, and the keys it leaves empty, which this driver and those before it may have
    /// filled.
    fn layout(&mut self) -> Result<(Layout, Vec<u8>), Lost>;
    /// Whether Shift is down and Caps Lock is on, once everything asked before is done.
    fn locks(&mut self) -> Result<(bool, bool), Lost>;
    /// Gives a key the characters.
    fn fill(&mut self, key: u8, symbols: Symbols) -> Result<(), Lost>;
    fn key(&mut self, key: u8, down: bool) -> Result<(), Lost>;
    /// Returns once everything asked before is done.
    fn sync(&mut self) -> Result<(), Lost>;
    /// Takes an event of an X screen, and answers whether the layout is another now.
    fn event(&mut self, _event: &ScreenEvent) -> bool {
        false
    }
}

impl Layout {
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

pub struct Keyboard<K> {
    keys: K,
    layout: Layout,
    /// The layout changed since it was read.
    stale: bool,
    held: Vec<Held>,
    spares: Vec<Spare>,
    /// Held keys that are up while text is entered.
    lifted: Vec<u8>,
    changed: bool,
}

impl<K: Keys> Keyboard<K> {
    /// The device of a keyboard nothing is held in.
    pub fn new(mut keys: K) -> Result<Self, Lost> {
        let (layout, empty) = keys.layout()?;
        let now = Instant::now();
        let used = now.checked_sub(REUSE).unwrap_or(now);
        Ok(Self {
            keys,
            layout,
            stale: false,
            held: Vec::new(),
            spares: empty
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

    fn refresh(&mut self) -> Result<(), Lost> {
        if std::mem::take(&mut self.stale) {
            (self.layout, _) = self.keys.layout()?;
            for spare in &mut self.spares {
                spare.symbols = spare
                    .symbols
                    .filter(|symbols| self.layout.of(spare.key) == *symbols);
            }
        }
        Ok(())
    }

    /// Finds or fills a key for a character, for any state of Shift or for the one it is `shift`. A
    /// new layout costs every program that has a window time, so the characters that come `next` get
    /// their keys in the same one.
    fn entry(
        &mut self,
        c: char,
        next: &str,
        lock: bool,
        shift: Option<bool>,
    ) -> Result<Entry, Lost> {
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
        let (missing, kept) = self.ahead(symbols, next, lock);
        let held = &self.held;
        let mut free: Vec<&mut Spare> = self
            .spares
            .iter_mut()
            .filter(|spare| held.iter().all(|held| held.key != spare.key))
            .filter(|spare| !kept.contains(&spare.key))
            .collect();
        free.sort_by_key(|spare| spare.used);
        free.truncate(missing.len());
        let Some(latest) = free.last() else {
            return Ok(Entry::Never);
        };
        let since = now.saturating_duration_since(latest.used);
        if since < REUSE {
            return Ok(Entry::Wait(REUSE - since));
        }
        let key = free[0].key;
        free[0].used = now;
        for (spare, symbols) in free.into_iter().zip(missing) {
            self.keys.fill(spare.key, symbols)?;
            spare.symbols = Some(symbols);
            if let Some(at) = self
                .layout
                .keys
                .get_mut(usize::from(spare.key - self.layout.first))
            {
                *at = symbols;
            }
        }
        let shift = writes(symbols, false, lock) != symbol;
        Ok(Entry::Key(key, shift))
    }

    /// What no key writes of `first` and the characters that come next, as many as there are spare
    /// keys for, and the spare keys that write some of them already.
    fn ahead(&self, first: Symbols, next: &str, lock: bool) -> (Vec<Symbols>, Vec<u8>) {
        let (mut missing, mut kept) = (vec![first], Vec::new());
        for c in next.chars() {
            if missing.len() + kept.len() + self.held.len() >= self.spares.len() {
                break;
            }
            let (Some(symbol), Some(symbols)) = (symbol(c), symbols(c)) else {
                continue;
            };
            match self.layout.find(symbol, lock, &[false, true], &self.held) {
                Some((key, _)) => {
                    if self.spares.iter().any(|spare| spare.key == key) && !kept.contains(&key) {
                        kept.push(key);
                    }
                }
                None => {
                    if !missing.contains(&symbols) {
                        missing.push(symbols);
                    }
                }
            }
        }
        (missing, kept)
    }

    /// Lets the held keys that `which` names go for as long as the action runs.
    fn lift(&mut self, which: impl Fn(&Layout, &Held) -> bool) -> Result<(), Lost> {
        for held in &self.held {
            if which(&self.layout, held) && !self.lifted.contains(&held.key) {
                self.keys.key(held.key, false)?;
                self.lifted.push(held.key);
            }
        }
        Ok(())
    }

    fn press(&mut self, code: u32, text: &str) -> Result<Result<(), String>, Lost> {
        let place = u8::try_from(code)
            .ok()
            .and_then(|code| code.checked_add(EVDEV))
            .filter(|key| code != 0 && *key >= self.layout.first);
        let Some(place) = place else {
            return Ok(Err(format!("the keyboard has no key {code}")));
        };
        if self.held.iter().any(|held| held.code == code) {
            return Ok(Ok(()));
        }
        let mut key = place;
        if let Some(c) = single(text.chars()) {
            let (shift, lock) = self.keys.locks()?;
            let place = self.layout.of(place);
            let keypad = |symbol: u32| KEYPAD.contains(&symbol) && symbol - 0xff80 == u32::from(c);
            let same = symbol(c) == Some(writes(place, shift, lock));
            if !same && !keypad(place.0) && !keypad(place.1) {
                // AltGr made the character under the client's layout, and is Alt under this one.
                self.lift(|_, held| held.code == ALT_GR)?;
                match self.entry(c, "", lock, Some(shift))? {
                    Entry::Key(other, _) => key = other,
                    Entry::Wait(_) | Entry::Never => {
                        return Ok(Err("no key is free for the text".into()));
                    }
                }
            }
        }
        self.keys.key(key, true)?;
        self.held.push(Held { code, key });
        Ok(Ok(()))
    }

    fn release(&mut self, code: u32) -> Result<(), Lost> {
        if let Some(at) = self.held.iter().position(|held| held.code == code) {
            let held = self.held.remove(at);
            self.keys.key(held.key, false)?;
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
            self.keys.sync()?;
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
            let (_, lock) = self.keys.locks()?;
            let (key, shift) = match self.entry(c, &text[*at + c.len_utf8()..], lock, None)? {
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
                self.keys.key(shift, true)?;
            }
            self.keys.key(key, true)?;
            self.keys.key(key, false)?;
            if let Some(shift) = shift {
                self.keys.key(shift, false)?;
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

impl<K: Keys> Device for Keyboard<K> {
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
        self.keys.sync()?;
        Ok(step)
    }

    fn settle(&mut self) -> Result<(), Lost> {
        for key in std::mem::take(&mut self.lifted) {
            if self.held.iter().any(|held| held.key == key) {
                self.keys.key(key, true)?;
            }
        }
        self.keys.sync()
    }

    fn neutral(&mut self) -> Result<(), Lost> {
        self.lifted.clear();
        for held in std::mem::take(&mut self.held) {
            self.keys.key(held.key, false)?;
        }
        self.keys.sync()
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
        Ok((Some(Observed::now(event)), None))
    }

    fn event(&mut self, event: &ScreenEvent, _: Instant) -> Result<(), Lost> {
        self.stale |= self.keys.event(event);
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
