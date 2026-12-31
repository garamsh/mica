//! The driver of one device of a computer, in the guest: the monitor, the pointer or the keyboard of an
//! X screen or a Wayland compositor, the elements of an X screen, or the speaker or the microphone of a
//! sound server. It serves the Driver contract,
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
mod sound;
mod speaker;
mod wayland;
mod windows;
mod x11;

use std::process::ExitCode;
use std::sync::mpsc::{SyncSender, sync_channel};

pub use listen::Listener;

use device::{Device, Kind, Lost, Server};
use host::Input;

/// Says that the process is the inner one of the two a holding device runs as (`guard`).
const GUARDED: &str = "--guarded";

/// How many messages wait for the driver's thread, over all connections.
const WAITING: usize = 64;

/// The argument before the device of a Wayland compositor.
const WAYLAND: &str = "wayland";

/// Runs the program `name` with its arguments: `<kind>`, or `wayland <kind>`, and then what `listen`
/// reads the listener from.
pub fn main(
    name: &str,
    usage: &str,
    listen: fn(&[String]) -> Result<Listener, String>,
) -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let guarded = args.first().is_some_and(|a| a == GUARDED);
    let own = &args[usize::from(guarded)..];
    let (server, own) = match own.split_first() {
        Some((first, rest)) if first == WAYLAND => (Server::Wayland, rest),
        _ => (Server::X, own),
    };
    let kind = own.first().and_then(|a| Kind::named(a));
    let Some(kind) = kind.filter(|kind| kind.is_of(server)) else {
        eprintln!(
            "usage: {name} monitor|pointer|keyboard|speaker|microphone|elements {usage}\n\
             \x20      {name} {WAYLAND} monitor|pointer|keyboard {usage}"
        );
        return ExitCode::from(2);
    };
    let ran = if kind.holds() && !guarded {
        guard::run(server, kind, GUARDED, &args)
    } else {
        listen(&own[1..]).and_then(|listener| serve(server, kind, listener, guarded))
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
fn device(server: Server, kind: Kind, inputs: &SyncSender<Input>) -> Result<Box<dyn Device>, Lost> {
    match (kind, server) {
        (Kind::Monitor, Server::X) => on_x(inputs, |screen| {
            let picture = x11::monitor::Monitor::new(screen)?;
            Ok(Box::new(monitor::Monitor::new(picture)))
        }),
        (Kind::Monitor, Server::Wayland) => on_wayland(inputs, |screen| {
            let picture = wayland::monitor::Monitor::new(screen)?;
            Ok(Box::new(monitor::Monitor::new(picture)))
        }),
        (Kind::Pointer, Server::X) => on_x(inputs, |screen| {
            let cursor = x11::pointer::Pointer::new(screen)?;
            Ok(Box::new(pointer::Pointer::new(cursor)))
        }),
        (Kind::Pointer, Server::Wayland) => on_wayland(inputs, |screen| {
            let cursor = wayland::pointer::Pointer::new(screen)?;
            Ok(Box::new(pointer::Pointer::new(cursor)))
        }),
        (Kind::Keyboard, Server::X) => on_x(inputs, |screen| {
            let keys = x11::keyboard::Keyboard::new(screen)?;
            Ok(Box::new(keyboard::Keyboard::new(keys)?))
        }),
        (Kind::Keyboard, Server::Wayland) => on_wayland(inputs, |screen| {
            let keys = wayland::keyboard::Keyboard::new(screen)?;
            Ok(Box::new(keyboard::Keyboard::new(keys)?))
        }),
        (Kind::Elements, _) => on_x(inputs, |screen| {
            Ok(Box::new(elements::Elements::new(screen, inputs.clone())?))
        }),
        (Kind::Speaker, _) => Ok(Box::new(speaker::Speaker::new(inputs.clone())?)),
        (Kind::Microphone, _) => Ok(Box::new(microphone::Microphone::new(inputs.clone())?)),
    }
}

fn on_x(
    inputs: &SyncSender<Input>,
    make: impl FnOnce(x11::screen::Screen) -> Result<Box<dyn Device>, Lost>,
) -> Result<Box<dyn Device>, Lost> {
    let screen = x11::screen::Screen::connect()?;
    let device = make(screen.clone())?;
    screen.listen(inputs.clone());
    Ok(device)
}

fn on_wayland<S: wayland::screen::Events>(
    inputs: &SyncSender<Input>,
    make: impl FnOnce(wayland::screen::Screen<S>) -> Result<Box<dyn Device>, Lost>,
) -> Result<Box<dyn Device>, Lost> {
    let screen = wayland::screen::Screen::connect()?;
    screen.listen(inputs.clone());
    make(screen)
}

/// Serves one device until what it lives on or its guard is gone.
fn serve(server: Server, kind: Kind, listener: Listener, guarded: bool) -> Result<(), String> {
    let (inputs, received) = sync_channel(WAITING);
    let device = device(server, kind, &inputs).map_err(|e| e.to_string())?;
    listener.listen(kind, inputs.clone());
    if guarded {
        guard::end_with_the_guard(inputs);
    }
    host::Driver::new(kind, device)
        .run(&received)
        .map_err(|e| e.to_string())
}
