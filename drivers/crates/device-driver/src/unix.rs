//! `mica-device-driver-unix [wayland] <device> <socket>`: the drivers of `mica-device-driver` on a Unix
//! socket, for tests outside a virtual machine. This binary is not shipped.

use std::process::ExitCode;

use device_driver::Listener;

fn listen(args: &[String]) -> Result<Listener, String> {
    let [path] = args else {
        return Err("one socket path is required".into());
    };
    Listener::unix(path).map_err(|e| format!("listen on {path}: {e}"))
}

fn main() -> ExitCode {
    device_driver::main("mica-device-driver-unix", "<socket>", listen)
}
