//! The devices of a screen that a Wayland compositor draws. The compositor has to offer wlroots'
//! protocols for screen copies, output management and virtual pointers, and the one for virtual
//! keyboards (docs/adr/0258-wayland-screen.md).

pub mod keyboard;
pub mod monitor;
pub mod pointer;
pub mod screen;

use crate::device::{Kind, Lost};

/// Lets go what is down in a device of a driver that is gone.
pub fn let_go(kind: Kind) -> Result<(), Lost> {
    match kind {
        // It does so first of all.
        Kind::Pointer => pointer::Pointer::new(screen::Screen::connect_now()?).map(drop),
        // The compositor does it for a virtual keyboard that is gone, and nothing is held in the rest.
        Kind::Keyboard | Kind::Monitor | Kind::Speaker | Kind::Microphone | Kind::Elements => {
            Ok(())
        }
    }
}
