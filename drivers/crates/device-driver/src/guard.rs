//! Keeps keys and buttons from staying down when a driver dies. What XTest pressed stays pressed when
//! the program that pressed it ends, so a device that holds runs as two processes: the driver, and its
//! guard, which lets everything go once the driver is gone. When the guard is gone the driver lets go
//! and ends.

use std::io::{copy, sink, stdin};
use std::os::unix::process::CommandExt;
use std::process::{Command, Stdio};
use std::sync::mpsc::SyncSender;
use std::thread;
use std::time::Duration;

use crate::device::Kind;
use crate::host::Input;
use crate::screen::Screen;

/// How long after the driver's end its last requests may still reach the screen.
const LAST_REQUESTS: Duration = Duration::from_millis(100);

/// Runs this program again as the driver, and lets everything go when it ends.
pub fn run(kind: Kind, guarded: &str, args: &[String]) -> Result<(), String> {
    let program = std::env::current_exe().map_err(|e| format!("find this program: {e}"))?;
    let mut driver = Command::new(program)
        .arg(guarded)
        .args(args)
        .stdin(Stdio::piped())
        // A signal to the service's group reaches the guard alone, whose end the driver sees.
        .process_group(0)
        .spawn()
        .map_err(|e| format!("start the driver: {e}"))?;
    // wait would close it, and the driver takes that for the guard's end.
    let _open = driver.stdin.take();
    let ended = driver
        .wait()
        .map_err(|e| format!("wait for the driver: {e}"))?;
    // With no screen there is nothing to let go.
    if let Ok(screen) = Screen::connect_now() {
        for _ in 0..2 {
            screen.let_go(kind).ok();
            thread::sleep(LAST_REQUESTS);
        }
    }
    if ended.success() {
        Ok(())
    } else {
        Err(format!("the driver ended: {ended}"))
    }
}

/// Tells the driver's thread when the guard is gone.
pub fn end_with_the_guard(inputs: SyncSender<Input>) {
    thread::spawn(move || {
        // Nothing is ever written, so this returns when the guard's end is closed.
        copy(&mut stdin(), &mut sink()).ok();
        inputs.send(Input::Close).ok();
    });
}
