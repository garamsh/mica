//! The driver of one device of a computer, in the guest: the monitor, the pointer, the keyboard or the
//! elements of an X screen, or the speaker or the microphone of a sound server. It serves the Driver contract,
//! version v1alpha1, to the computer's host (docs/architecture/device-driver.md).

mod accessibility;
mod device;
mod elements;
mod guard;
mod host;
mod keyboard;
mod listen;
mod memory;
mod messages;
mod microphone;
mod monitor;
mod pointer;
mod screen;
mod sound;
mod speaker;
mod windows;

use std::process::ExitCode;
use std::sync::mpsc::{SyncSender, sync_channel};

pub use listen::Listener;

use device::{Device, Kind, Lost};
use host::Input;
use screen::Screen;

/// Says that the process is the inner one of the two a holding device runs as (`guard`).
const GUARDED: &str = "--guarded";

/// How many messages wait for the driver's thread, over all connections.
const WAITING: usize = 64;

/// Runs the program `name` with its arguments: `<kind>` and then what `listen` reads the listener
/// from.
pub fn main(
    name: &str,
    usage: &str,
    listen: fn(&[String]) -> Result<Listener, String>,
) -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let guarded = args.first().is_some_and(|a| a == GUARDED);
    let own = &args[usize::from(guarded)..];
    let Some(kind) = own.first().and_then(|a| Kind::named(a)) else {
        eprintln!("usage: {name} monitor|pointer|keyboard|speaker|microphone|elements {usage}");
        return ExitCode::from(2);
    };
    let ran = if kind.holds() && !guarded {
        guard::run(kind, GUARDED, &args)
    } else {
        listen(&own[1..]).and_then(|listener| serve(kind, listener, guarded))
    };
    match ran {
        Ok(()) => ExitCode::SUCCESS,
        Err(why) => {
            eprintln!("{name}: {why}");
            ExitCode::FAILURE
        }
    }
}

/// The device, which tells `inputs` what happens to it.
fn device(kind: Kind, inputs: &SyncSender<Input>) -> Result<Box<dyn Device>, Lost> {
    let on_screen = |make: &dyn Fn(Screen) -> Result<Box<dyn Device>, Lost>| {
        let screen = Screen::connect()?;
        let device = make(screen.clone())?;
        screen.listen(inputs.clone());
        Ok(device)
    };
    match kind {
        Kind::Monitor => on_screen(&|screen| Ok(Box::new(monitor::Monitor::new(screen)?))),
        Kind::Pointer => on_screen(&|screen| Ok(Box::new(pointer::Pointer::new(screen)?))),
        Kind::Keyboard => on_screen(&|screen| Ok(Box::new(keyboard::Keyboard::new(screen)?))),
        Kind::Elements => {
            on_screen(&|screen| Ok(Box::new(elements::Elements::new(screen, inputs.clone())?)))
        }
        Kind::Speaker => Ok(Box::new(speaker::Speaker::new(inputs.clone())?)),
        Kind::Microphone => Ok(Box::new(microphone::Microphone::new(inputs.clone())?)),
    }
}

/// Serves one device until what it lives on or its guard is gone.
fn serve(kind: Kind, listener: Listener, guarded: bool) -> Result<(), String> {
    let (inputs, received) = sync_channel(WAITING);
    let device = device(kind, &inputs).map_err(|e| e.to_string())?;
    listener.listen(kind, inputs.clone());
    if guarded {
        guard::end_with_the_guard(inputs);
    }
    host::Driver::new(kind, device)
        .run(&received)
        .map_err(|e| e.to_string())
}
