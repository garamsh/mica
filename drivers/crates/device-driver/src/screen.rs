//! The connection to the X screen that `DISPLAY` names, and what every device asks of it.

use std::sync::Arc;
use std::sync::mpsc::SyncSender;
use std::thread;
use std::time::{Duration, Instant};

use x11rb::connection::{Connection, RequestConnection};
use x11rb::errors::{ConnectError, ConnectionError, ReplyError, ReplyOrIdError};
use x11rb::protocol::xproto::{
    BUTTON_PRESS_EVENT, BUTTON_RELEASE_EVENT, ConnectionExt as _, KEY_PRESS_EVENT,
    KEY_RELEASE_EVENT, MOTION_NOTIFY_EVENT, Window,
};
use x11rb::protocol::xtest::ConnectionExt as _;
use x11rb::rust_connection::RustConnection;

use crate::device::Kind;
use crate::host::Input;

/// How long the screen may take to start.
const START: Duration = Duration::from_secs(30);
const RETRY: Duration = Duration::from_millis(100);

/// The highest button a driver presses, the wheel's among them.
const LAST_BUTTON: u8 = 9;

/// The screen is gone, or refused what a driver cannot do without.
#[derive(Debug, thiserror::Error)]
#[error("the X screen: {0}")]
pub struct Lost(String);

impl Lost {
    pub fn new(why: impl Into<String>) -> Self {
        Self(why.into())
    }
}

macro_rules! lost {
    ($($error:ty),*) => {$(
        impl From<$error> for Lost {
            fn from(error: $error) -> Self {
                Self(error.to_string())
            }
        }
    )*};
}

lost!(ConnectError, ConnectionError, ReplyError, ReplyOrIdError);

/// The X screen.
#[derive(Clone)]
pub struct Screen {
    pub conn: Arc<RustConnection>,
    pub root: Window,
}

impl Screen {
    /// Connects, and waits for a screen that is still starting.
    pub fn connect() -> Result<Self, Lost> {
        let begun = Instant::now();
        loop {
            match Self::connect_now() {
                Err(_) if begun.elapsed() < START => thread::sleep(RETRY),
                result => return result,
            }
        }
    }

    pub fn connect_now() -> Result<Self, Lost> {
        let (conn, number) = x11rb::connect(None)?;
        let root = conn.setup().roots[number].root;
        Ok(Self {
            conn: Arc::new(conn),
            root,
        })
    }

    /// Fails when the screen lacks an extension.
    pub fn needs(&self, extension: &'static str) -> Result<(), Lost> {
        match self.conn.extension_information(extension)? {
            Some(_) => Ok(()),
            None => Err(Lost::new(format!("it has no {extension}"))),
        }
    }

    /// Sends the screen's events, and its end, to `inputs`.
    pub fn listen(&self, inputs: SyncSender<Input>) {
        let conn = self.conn.clone();
        thread::spawn(move || {
            loop {
                let (input, over) = match conn.wait_for_event() {
                    Ok(event) => (Input::Screen(Box::new(event)), false),
                    Err(error) => (Input::Broken(format!("the X screen: {error}")), true),
                };
                if inputs.send(input).is_err() || over {
                    return;
                }
            }
        });
    }

    /// The size of the picture.
    pub fn size(&self) -> Result<(u32, u32), Lost> {
        let root = self.conn.get_geometry(self.root)?.reply()?;
        Ok((root.width.into(), root.height.into()))
    }

    /// Returns once the screen has done everything asked before.
    pub fn sync(&self) -> Result<(), Lost> {
        self.conn.get_input_focus()?.reply()?;
        Ok(())
    }

    fn fake(&self, event: u8, detail: u8, x: i16, y: i16) -> Result<(), Lost> {
        self.conn
            .xtest_fake_input(event, detail, x11rb::CURRENT_TIME, self.root, x, y, 0)?;
        Ok(())
    }

    pub fn key(&self, key: u8, down: bool) -> Result<(), Lost> {
        let event = if down {
            KEY_PRESS_EVENT
        } else {
            KEY_RELEASE_EVENT
        };
        self.fake(event, key, 0, 0)
    }

    pub fn button(&self, button: u8, down: bool) -> Result<(), Lost> {
        let event = if down {
            BUTTON_PRESS_EVENT
        } else {
            BUTTON_RELEASE_EVENT
        };
        self.fake(event, button, 0, 0)
    }

    pub fn move_to(&self, x: i16, y: i16) -> Result<(), Lost> {
        self.fake(MOTION_NOTIFY_EVENT, 0, x, y)
    }

    /// Lets go what is down in a device, whoever pressed it by XTest.
    pub fn let_go(&self, kind: Kind) -> Result<(), Lost> {
        match kind {
            Kind::Monitor => {}
            // The state X gives has no bit for a button above the fifth. Releasing one that is not
            // down does nothing.
            Kind::Pointer => {
                for button in 1..=LAST_BUTTON {
                    self.button(button, false)?;
                }
            }
            Kind::Keyboard => {
                let down = self.conn.query_keymap()?.reply()?.keys;
                for key in 0..=u8::MAX {
                    if down[usize::from(key / 8)] & (1 << (key % 8)) != 0 {
                        self.key(key, false)?;
                    }
                }
            }
        }
        self.sync()
    }
}
