//! `mica-device-driver monitor|pointer|keyboard|speaker|microphone|elements --port <vsock port>`: the
//! driver of one device of the X screen that `DISPLAY` names or the sound server that `PULSE_SERVER`
//! names, for the host of the virtual machine it runs in. The elements also need the accessibility bus
//! that `AT_SPI_BUS_ADDRESS` names. `mica-device-driver wayland monitor|pointer|keyboard --port <vsock
//! port>` drives the screen of the compositor that `WAYLAND_DISPLAY` names.

use std::process::ExitCode;

use device_driver::Listener;

fn listen(args: &[String]) -> Result<Listener, String> {
    let [flag, port] = args else {
        return Err("--port and a vsock port are required".into());
    };
    if flag != "--port" {
        return Err(format!("unexpected argument {flag:?}"));
    }
    let port = port
        .parse()
        .map_err(|_| format!("{port:?} is not a port"))?;
    Listener::vsock(port).map_err(|e| format!("listen on vsock port {port}: {e}"))
}

fn main() -> ExitCode {
    device_driver::main("mica-device-driver", "--port <vsock port>", listen)
}
