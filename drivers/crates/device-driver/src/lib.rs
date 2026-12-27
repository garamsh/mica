//! The driver of one device of a computer, in the guest: the monitor, the pointer or the keyboard of
//! an X screen. It serves the Driver contract, version v1alpha1, to the computer's host
//! (docs/architecture/device-driver.md).

mod device;
mod guard;
mod host;
mod keyboard;
mod listen;
mod memory;
mod messages;
mod monitor;
mod pointer;
mod screen;

use std::process::ExitCode;
use std::sync::mpsc::sync_channel;

pub use listen::Listener;

use device::{Device, Kind};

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
        eprintln!("usage: {name} monitor|pointer|keyboard {usage}");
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

/// Serves one device until its screen or its guard is gone.
fn serve(kind: Kind, listener: Listener, guarded: bool) -> Result<(), String> {
    let screen = screen::Screen::connect().map_err(|e| e.to_string())?;
    let device: Box<dyn Device> = match kind {
        Kind::Monitor => monitor::Monitor::new(screen.clone()).map(|d| Box::new(d) as _),
        Kind::Pointer => pointer::Pointer::new(screen.clone()).map(|d| Box::new(d) as _),
        Kind::Keyboard => keyboard::Keyboard::new(screen.clone()).map(|d| Box::new(d) as _),
    }
    .map_err(|e| e.to_string())?;
    let (inputs, received) = sync_channel(WAITING);
    screen.listen(inputs.clone());
    listener.listen(kind, inputs.clone());
    if guarded {
        guard::end_with_the_guard(inputs);
    }
    host::Driver::new(kind, device)
        .run(&received)
        .map_err(|e| e.to_string())
}
