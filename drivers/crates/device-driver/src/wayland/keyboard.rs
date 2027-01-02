//! The keys of a compositor, by a virtual keyboard. Its layout is the driver's own, the US one, so
//! there is nothing to ask of the compositor, and the keys it leaves empty are the driver's to fill.

use std::fmt::Write as _;
use std::io::Write as _;
use std::os::fd::AsFd;

use wayland_client::delegate_noop;
use wayland_client::protocol::wl_keyboard::{KeyState, KeymapFormat};
use wayland_client::protocol::wl_seat::WlSeat;
use wayland_protocols_misc::zwp_virtual_keyboard_v1::client::zwp_virtual_keyboard_manager_v1::ZwpVirtualKeyboardManagerV1;
use wayland_protocols_misc::zwp_virtual_keyboard_v1::client::zwp_virtual_keyboard_v1::ZwpVirtualKeyboardV1;

use super::pointer::milliseconds;
use super::screen::{Screen, ignore_the_registry, lost, memory};
use crate::device::Lost;
use crate::keyboard::{EVDEV, Keys, Layout, RETURN, Symbols, TAB, is_letter};

/// The keys that write a character, by the evdev code each row begins with, without and with Shift.
const CHARACTERS: [(u8, &str, &str); 6] = [
    (2, "1234567890-=", "!@#$%^&*()_+"),
    (16, "qwertyuiop[]", "QWERTYUIOP{}"),
    (30, "asdfghjkl;'`", "ASDFGHJKL:\"~"),
    (43, "\\zxcvbnm,./", "|ZXCVBNM<>?"),
    (57, " ", " "),
    (86, "<", ">"),
];

/// Other keys that enter something in a text, by their evdev codes: Tab, Return and the keypad.
const OTHERS: [(u8, u32, u32); 17] = [
    (15, TAB, 0xfe20),
    (28, RETURN, RETURN),
    (55, 0xffaa, 0xffaa),
    (71, 0xff95, 0xffb7),
    (72, 0xff97, 0xffb8),
    (73, 0xff9a, 0xffb9),
    (74, 0xffad, 0xffad),
    (75, 0xff96, 0xffb4),
    (76, 0xff9d, 0xffb5),
    (77, 0xff98, 0xffb6),
    (78, 0xffab, 0xffab),
    (79, 0xff9c, 0xffb1),
    (80, 0xff99, 0xffb2),
    (81, 0xff9b, 0xffb3),
    (82, 0xff9e, 0xffb0),
    (83, 0xff9f, 0xffae),
    (98, 0xffaf, 0xffaf),
];

/// The keys of the layout's modifiers, in xkb's order: Shift, Lock, Control and Mod1 to Mod5.
const MODIFIERS: [&[u8]; 8] = [
    &[50, 62],
    &[66],
    &[37, 105],
    &[64, 108],
    &[77],
    &[203],
    &[133, 134],
    &[92],
];
const SHIFT: u32 = 1;
const CAPS_LOCK: u32 = 1 << 1;
const NUM_LOCK: u32 = 1 << 4;
/// These stay on when their key is up, until it is pressed again.
const LOCKS: u32 = CAPS_LOCK | NUM_LOCK;

/// Keys no US keyboard has. A layout may give some of them a function; here they write characters.
const SPARES: [u8; 24] = [
    97, 103, 120, 132, 149, 154, 168, 178, 183, 184, 192, 193, 194, 195, 196, 197, 202, 217, 219,
    222, 230, 248, 249, 250,
];

/// The device takes no event but what the registry says.
pub struct Nothing;

ignore_the_registry!(Nothing);
delegate_noop!(Nothing: ignore WlSeat);
delegate_noop!(Nothing: ZwpVirtualKeyboardManagerV1);
delegate_noop!(Nothing: ZwpVirtualKeyboardV1);

pub struct Keyboard {
    screen: Screen<Nothing>,
    device: ZwpVirtualKeyboardV1,
    /// The characters of each of `SPARES`.
    filled: [Option<Symbols>; SPARES.len()],
    /// The compositor's keymap lacks some of `filled`.
    behind: bool,
    down: Vec<u8>,
    /// The modifiers that are locked, a bit each in the order of `MODIFIERS`.
    locked: u32,
}

/// The modifier of a key, as its bit.
fn modifier(key: u8) -> u32 {
    MODIFIERS
        .iter()
        .zip(0..)
        .filter(|(keys, _)| keys.contains(&key))
        .map(|(_, bit)| 1 << bit)
        .sum()
}

/// The keymap of the layout and what the spare keys write.
fn keymap(filled: &[Option<Symbols>]) -> String {
    let mut names = String::new();
    let mut keys = String::new();
    for (key, symbols) in SPARES.iter().zip(filled) {
        // A String takes all that is written to it.
        writeln!(names, "override <M{key}> = {key};").ok();
        if let Some(symbols) = symbols {
            let of = if is_letter(*symbols) {
                "ALPHABETIC"
            } else {
                "TWO_LEVEL"
            };
            writeln!(
                keys,
                "override key <M{key}> {{ type= \"{of}\", symbols[Group1]= [ {:#x}, {:#x} ] }};",
                symbols.0, symbols.1
            )
            .ok();
        }
    }
    format!(
        "xkb_keymap {{\n\
         xkb_keycodes \"mica\" {{ include \"evdev+aliases(qwerty)\"\n{names}}};\n\
         xkb_types \"mica\" {{ include \"complete\" }};\n\
         xkb_compatibility \"mica\" {{ include \"complete\" }};\n\
         xkb_symbols \"mica\" {{ include \"pc+us+inet(evdev)\"\n{keys}}};\n\
         }};\n"
    )
}

impl Keyboard {
    /// The keyboard with nothing down in it. What a virtual keyboard that is gone held, the
    /// compositor lets go itself.
    pub fn new(mut screen: Screen<Nothing>) -> Result<Self, Lost> {
        let requests = screen.requests();
        let seat: WlSeat = screen.bind(1..=1)?;
        let manager: ZwpVirtualKeyboardManagerV1 = screen.bind(1..=1)?;
        let device = manager.create_virtual_keyboard(&seat, &requests, ());
        let filled = [None; SPARES.len()];
        send_keymap(&device, &filled)?;
        device.modifiers(0, 0, 0, 0);
        screen.sync(&mut Nothing)?;
        Ok(Self {
            screen,
            device,
            filled,
            behind: false,
            down: Vec::new(),
            locked: 0,
        })
    }

    /// The modifiers whose keys are down.
    fn pressed(&self) -> u32 {
        self.down.iter().fold(0, |all, key| all | modifier(*key)) & !CAPS_LOCK
    }
}

fn send_keymap(device: &ZwpVirtualKeyboardV1, filled: &[Option<Symbols>]) -> Result<(), Lost> {
    let failed = |e| lost(format_args!("memory for the layout: {e}"));
    let mut text = keymap(filled).into_bytes();
    text.push(0);
    let mut file = memory("mica-keyboard", 0).map_err(failed)?;
    file.write_all(&text).map_err(failed)?;
    device.keymap(KeymapFormat::XkbV1.into(), file.as_fd(), text.len() as u32);
    Ok(())
}

impl Keys for Keyboard {
    fn layout(&mut self) -> Result<(Layout, Vec<u8>), Lost> {
        let mut keys = vec![Symbols::default(); usize::from(u8::MAX - EVDEV) + 1];
        for (first, plain, shifted) in CHARACTERS {
            for (at, (one, two)) in (usize::from(first)..).zip(plain.chars().zip(shifted.chars())) {
                keys[at] = (one.into(), two.into());
            }
        }
        for (at, one, two) in OTHERS {
            keys[usize::from(at)] = (one, two);
        }
        for (key, symbols) in SPARES.iter().zip(self.filled) {
            keys[usize::from(key - EVDEV)] = symbols.unwrap_or_default();
        }
        let layout = Layout {
            first: EVDEV,
            keys,
            modifiers: MODIFIERS.iter().map(|keys| keys.to_vec()).collect(),
        };
        Ok((layout, SPARES.to_vec()))
    }

    fn locks(&mut self) -> Result<(bool, bool), Lost> {
        Ok((self.pressed() & SHIFT != 0, self.locked & CAPS_LOCK != 0))
    }

    fn fill(&mut self, key: u8, symbols: Symbols) -> Result<(), Lost> {
        if let Some(at) = SPARES.iter().position(|spare| *spare == key) {
            self.filled[at] = Some(symbols);
            self.behind = true;
        }
        Ok(())
    }

    fn key(&mut self, key: u8, down: bool) -> Result<(), Lost> {
        if std::mem::take(&mut self.behind) {
            send_keymap(&self.device, &self.filled)?;
        }
        let state = if down {
            KeyState::Pressed
        } else {
            KeyState::Released
        };
        self.device
            .key(milliseconds(), u32::from(key - EVDEV), state.into());
        self.down.retain(|held| *held != key);
        if down {
            self.down.push(key);
            self.locked ^= modifier(key) & LOCKS;
        }
        // The compositor leaves the state of the modifiers to the virtual keyboard.
        if modifier(key) != 0 {
            self.device.modifiers(self.pressed(), 0, self.locked, 0);
        }
        Ok(())
    }

    fn sync(&mut self) -> Result<(), Lost> {
        self.screen.sync(&mut Nothing)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_key_is_of_its_modifier_alone() {
        assert_eq!(modifier(62), SHIFT);
        assert_eq!(modifier(66), CAPS_LOCK);
        assert_eq!(modifier(77), NUM_LOCK);
        assert_eq!(modifier(133), 1 << 6);
        assert_eq!(modifier(38), 0);
    }

    #[test]
    fn a_filled_key_is_in_the_keymap_and_an_empty_one_has_a_name_alone() {
        let mut filled = [None; SPARES.len()];
        filled[1] = Some((0x0100_d55c, 0x0100_d55c));
        filled[2] = Some((0xe9, 0xc9));
        let text = keymap(&filled);
        assert!(text.contains("override <M97> = 97;"));
        assert!(!text.contains("key <M97>"));
        assert!(text.contains(
            "key <M103> { type= \"TWO_LEVEL\", symbols[Group1]= [ 0x100d55c, 0x100d55c ] };"
        ));
        assert!(
            text.contains("key <M120> { type= \"ALPHABETIC\", symbols[Group1]= [ 0xe9, 0xc9 ] };")
        );
    }
}
