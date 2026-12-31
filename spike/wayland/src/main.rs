// probe app | probe drive <what>
use rustix::fs::{MemfdFlags, ftruncate, memfd_create};
use std::{
    io::Write,
    os::fd::AsFd,
    os::fd::OwnedFd,
    time::{Duration, Instant},
};
use wayland_client::{
    globals::{GlobalListContents, registry_queue_init},
    protocol::{wl_registry::WlRegistry, *},
    *,
};
use wayland_protocols::xdg::shell::client::{
    xdg_surface::{self, XdgSurface},
    xdg_toplevel::{self, XdgToplevel},
    xdg_wm_base::{self, XdgWmBase},
};
use wayland_protocols_misc::zwp_virtual_keyboard_v1::client::{
    zwp_virtual_keyboard_manager_v1::ZwpVirtualKeyboardManagerV1,
    zwp_virtual_keyboard_v1::ZwpVirtualKeyboardV1,
};
use wayland_protocols_wlr::{
    screencopy::v1::client::{
        zwlr_screencopy_frame_v1::{self, ZwlrScreencopyFrameV1},
        zwlr_screencopy_manager_v1::ZwlrScreencopyManagerV1,
    },
    virtual_pointer::v1::client::{
        zwlr_virtual_pointer_manager_v1::ZwlrVirtualPointerManagerV1,
        zwlr_virtual_pointer_v1::ZwlrVirtualPointerV1,
    },
};
#[derive(Default)]
struct S {
    info: Option<(u32, u32, u32, u32)>,
    done: bool,
    failed: bool,
    dmg: Vec<(u32, u32, u32, u32)>,
    t0: Option<Instant>,
    configured: bool,
    clicks: u32,
    dirty: bool,
    size: (i32, i32),
    at: (f64, f64),
    kb: bool,
    pt: bool,
}
macro_rules! quiet { ($($t:ty),*) => {$(impl Dispatch<$t,()> for S { fn event(_:&mut S,_:&$t,_:<$t as Proxy>::Event,_:&(),_:&Connection,_:&QueueHandle<S>){} })*}; }
quiet!(
    wl_compositor::WlCompositor,
    wl_shm::WlShm,
    wl_shm_pool::WlShmPool,
    wl_buffer::WlBuffer,
    wl_surface::WlSurface,
    wl_output::WlOutput,
    ZwlrScreencopyManagerV1,
    ZwlrVirtualPointerManagerV1,
    ZwlrVirtualPointerV1,
    ZwpVirtualKeyboardManagerV1,
    ZwpVirtualKeyboardV1
);
impl Dispatch<wl_seat::WlSeat, ()> for S {
    fn event(
        s: &mut S,
        b: &wl_seat::WlSeat,
        e: wl_seat::Event,
        _: &(),
        _: &Connection,
        h: &QueueHandle<S>,
    ) {
        if std::env::args().nth(1).as_deref() != Some("app") {
            return;
        }
        if let wl_seat::Event::Capabilities {
            capabilities: WEnum::Value(c),
        } = e
        {
            say(s, format!("caps {c:?}"));
            if c.contains(wl_seat::Capability::Keyboard) && !s.kb {
                s.kb = true;
                b.get_keyboard(h, ());
            }
            if c.contains(wl_seat::Capability::Pointer) && !s.pt {
                s.pt = true;
                b.get_pointer(h, ());
            }
        }
    }
}
impl Dispatch<WlRegistry, GlobalListContents> for S {
    fn event(
        _: &mut S,
        _: &WlRegistry,
        _: wl_registry::Event,
        _: &GlobalListContents,
        _: &Connection,
        _: &QueueHandle<S>,
    ) {
    }
}
impl Dispatch<ZwlrScreencopyFrameV1, ()> for S {
    fn event(
        s: &mut S,
        _: &ZwlrScreencopyFrameV1,
        e: zwlr_screencopy_frame_v1::Event,
        _: &(),
        _: &Connection,
        _: &QueueHandle<S>,
    ) {
        use zwlr_screencopy_frame_v1::Event::*;
        match e {
            Buffer {
                format,
                width,
                height,
                stride,
            } => s.info = Some((u32::from(format), width, height, stride)),
            Damage {
                x,
                y,
                width,
                height,
            } => s.dmg.push((x, y, width, height)),
            Ready { .. } => s.done = true,
            Failed => s.failed = true,
            _ => {}
        }
    }
}
impl Dispatch<XdgWmBase, ()> for S {
    fn event(
        _: &mut S,
        b: &XdgWmBase,
        e: xdg_wm_base::Event,
        _: &(),
        _: &Connection,
        _: &QueueHandle<S>,
    ) {
        if let xdg_wm_base::Event::Ping { serial } = e {
            b.pong(serial)
        }
    }
}
impl Dispatch<XdgSurface, ()> for S {
    fn event(
        s: &mut S,
        b: &XdgSurface,
        e: xdg_surface::Event,
        _: &(),
        _: &Connection,
        _: &QueueHandle<S>,
    ) {
        if let xdg_surface::Event::Configure { serial } = e {
            b.ack_configure(serial);
            s.configured = true;
            s.dirty = true
        }
    }
}
impl Dispatch<XdgToplevel, ()> for S {
    fn event(
        s: &mut S,
        _: &XdgToplevel,
        e: xdg_toplevel::Event,
        _: &(),
        _: &Connection,
        _: &QueueHandle<S>,
    ) {
        if let xdg_toplevel::Event::Configure { width, height, .. } = e {
            if width > 0 {
                s.size = (width, height)
            }
        }
    }
}
fn say(s: &S, m: String) {
    let _ = writeln!(
        std::io::stdout(),
        "{:>8.3} {m}",
        s.t0.unwrap().elapsed().as_secs_f64()
    );
}
impl Dispatch<wl_keyboard::WlKeyboard, ()> for S {
    fn event(
        s: &mut S,
        _: &wl_keyboard::WlKeyboard,
        e: wl_keyboard::Event,
        _: &(),
        _: &Connection,
        _: &QueueHandle<S>,
    ) {
        match e {
            wl_keyboard::Event::Keymap { fd, size, .. } => {
                let mut b = vec![0; size as usize];
                let f = std::fs::File::from(fd);
                let _ = std::os::unix::fs::FileExt::read_at(&f, &mut b, 0);
                let t = String::from_utf8_lossy(&b);
                say(
                    s,
                    format!(
                        "keymap {size} hangul={}",
                        t.contains("Hangul") || t.contains("U0AC00") || t.contains("UAC00")
                    ),
                )
            }
            e => say(s, format!("{e:?}").replace("WlSurface", "")),
        }
    }
}
impl Dispatch<wl_pointer::WlPointer, ()> for S {
    fn event(
        s: &mut S,
        _: &wl_pointer::WlPointer,
        e: wl_pointer::Event,
        _: &(),
        _: &Connection,
        _: &QueueHandle<S>,
    ) {
        match &e {
            wl_pointer::Event::Frame => return,
            wl_pointer::Event::Motion {
                surface_x,
                surface_y,
                ..
            } => s.at = (*surface_x, *surface_y),
            wl_pointer::Event::Button {
                state: WEnum::Value(wl_pointer::ButtonState::Pressed),
                ..
            } => {
                s.clicks += 1;
                s.dirty = true
            }
            _ => {}
        }
        if std::env::var("QUIET").is_err() {
            say(s, format!("{e:?}"))
        }
    }
}
fn mem(n: usize) -> (OwnedFd, std::fs::File) {
    let f = memfd_create("p", MemfdFlags::CLOEXEC).unwrap();
    ftruncate(&f, n as u64).unwrap();
    let g = f.try_clone().unwrap();
    (f, g.into())
}
fn main() {
    let args: Vec<String> = std::env::args().collect();
    let c = Connection::connect_to_env().unwrap();
    let (g, mut q) = registry_queue_init::<S>(&c).unwrap();
    let h = q.handle();
    let mut s = S {
        t0: Some(Instant::now()),
        size: (640, 480),
        ..S::default()
    };
    let shm: wl_shm::WlShm = g.bind(&h, 1..=1, ()).unwrap();
    let seat: wl_seat::WlSeat = g.bind(&h, 1..=5, ()).unwrap();
    if args[1] == "app" {
        let comp: wl_compositor::WlCompositor = g.bind(&h, 1..=4, ()).unwrap();
        let wm: XdgWmBase = g.bind(&h, 1..=1, ()).unwrap();
        let surf = comp.create_surface(&h, ());
        let xs = wm.get_xdg_surface(&surf, &h, ());
        let top = xs.get_toplevel(&h, ());
        top.set_title("probe".into());
        top.set_fullscreen(None);
        surf.commit();
        loop {
            q.blocking_dispatch(&mut s).unwrap();
            if s.dirty && s.configured {
                s.dirty = false;
                let (w, hh) = s.size;
                let n = (w * hh * 4) as usize;
                let (f, file) = mem(n);
                let col = (s.clicks * 0x3500 & 0xff00 | 0xff0000 | 0xff000000u32).to_le_bytes();
                let row: Vec<u8> = col.iter().copied().cycle().take(n).collect();
                std::os::unix::fs::FileExt::write_all_at(&file, &row, 0).unwrap();
                let p = shm.create_pool(f.as_fd(), n as i32, &h, ());
                let b = p.create_buffer(0, w, hh, w * 4, wl_shm::Format::Xrgb8888, &h, ());
                surf.attach(Some(&b), 0, 0);
                if s.clicks == 0 {
                    surf.damage_buffer(0, 0, w, hh)
                } else {
                    surf.damage_buffer(s.at.0 as i32, s.at.1 as i32, 8, 8)
                };
                surf.commit();
                p.destroy();
                let _ = c.flush();
            }
        }
    }
    let out: wl_output::WlOutput = g.bind(&h, 1..=4, ()).unwrap();
    let cap: ZwlrScreencopyManagerV1 = g.bind(&h, 3..=3, ()).unwrap();
    let vpm: ZwlrVirtualPointerManagerV1 = g.bind(&h, 1..=2, ()).unwrap();
    let vkm: ZwpVirtualKeyboardManagerV1 = g.bind(&h, 1..=1, ()).unwrap();
    let what = args[2].as_str();
    let ms = || s_time();
    if what == "press-die" {
        let p = vpm.create_virtual_pointer(Some(&seat), &h, ());
        p.motion_absolute(ms(), 100, 100, 800, 600);
        p.frame();
        p.button(ms(), 272, wl_pointer::ButtonState::Pressed);
        p.frame();
        q.roundtrip(&mut s).unwrap();
        std::thread::sleep(Duration::from_millis(300));
        println!("pointer dies");
        return;
    }
    if what == "let-go" {
        let p = vpm.create_virtual_pointer(Some(&seat), &h, ());
        for b in [272, 273, 274, 275, 276] {
            p.button(ms(), b, wl_pointer::ButtonState::Released);
        }
        p.frame();
        q.roundtrip(&mut s).unwrap();
        return;
    }
    if what == "keys" {
        let k = vkm.create_virtual_keyboard(&seat, &h, ());
        let map = |n: &str| {
            let t = format!(
                "xkb_keymap {{ xkb_keycodes {{ include \"evdev+aliases(qwerty)\" }}; xkb_types {{ include \"complete\" }}; xkb_compat {{ include \"complete\" }}; xkb_symbols {{ include \"pc+us+inet(evdev)\" {n} }}; }};\0"
            );
            let (f, file) = mem(t.len());
            std::os::unix::fs::FileExt::write_all_at(&file, t.as_bytes(), 0).unwrap();
            k.keymap(1, f.as_fd(), t.len() as u32);
        };
        map("");
        k.key(ms(), 42, 1);
        k.modifiers(1, 0, 0, 0);
        k.key(ms(), 30, 1);
        k.key(ms(), 30, 0);
        q.roundtrip(&mut s).unwrap();
        map("key <I248> { [ UAC00 ] };");
        k.key(ms(), 240, 1);
        k.key(ms(), 240, 0);
        k.key(ms(), 31, 1);
        q.roundtrip(&mut s).unwrap();
        std::thread::sleep(Duration::from_millis(300));
        println!("keyboard dies");
        return;
    }
    // latency
    let p = vpm.create_virtual_pointer(Some(&seat), &h, ());
    let n = 100;
    let mut t = vec![];
    let mut buf = None;
    let mut frames = 0;
    let f0 = cap.capture_output(0, &out, &h, ());
    while s.info.is_none() {
        q.blocking_dispatch(&mut s).unwrap();
    }
    let (fm, w, hh, st) = s.info.unwrap();
    println!("format {fm:#x} {w}x{hh} stride {st}");
    let len = (st * hh) as usize;
    let (fd, _file) = mem(len);
    let pool = shm.create_pool(fd.as_fd(), len as i32, &h, ());
    buf.replace(pool.create_buffer(
        0,
        w as i32,
        hh as i32,
        st as i32,
        wl_shm::Format::try_from(fm).unwrap(),
        &h,
        (),
    ));
    let b = buf.unwrap();
    f0.copy(&b);
    while !s.done {
        q.blocking_dispatch(&mut s).unwrap();
    }
    f0.destroy();
    println!("first whole, damage {:?}", s.dmg);
    let mut last = vec![];
    let mut arm = |s: &mut S| {
        s.done = false;
        s.dmg.clear();
        let f = cap.capture_output(0, &out, &h, ());
        f.copy_with_damage(&b);
        f
    };
    let mut f = arm(&mut s);
    q.roundtrip(&mut s).unwrap();
    for i in 0..n {
        p.motion_absolute(ms(), 100 + i * 3, 100, w, hh);
        p.frame();
        q.flush().unwrap();
        let e = Instant::now();
        while e.elapsed() < Duration::from_millis(40) {
            drop(c.prepare_read().map(|g| {
                let _ = rustix::event::poll(
                    &mut [rustix::event::PollFd::new(
                        &g.connection_fd(),
                        rustix::event::PollFlags::IN,
                    )],
                    Some(&rustix::time::Timespec {
                        tv_sec: 0,
                        tv_nsec: 5_000_000,
                    }),
                );
                let _ = g.read();
            }));
            q.dispatch_pending(&mut s).unwrap();
            if s.done {
                frames += 1;
                if i < 2 {
                    println!("move frame damage {:?}", s.dmg)
                }
                f.destroy();
                f = arm(&mut s);
                q.flush().unwrap();
            }
        }
        let e = Instant::now();
        p.button(ms(), 272, wl_pointer::ButtonState::Pressed);
        p.frame();
        p.button(ms(), 272, wl_pointer::ButtonState::Released);
        p.frame();
        q.flush().unwrap();
        while !s.done {
            q.blocking_dispatch(&mut s).unwrap();
        }
        t.push(e.elapsed().as_secs_f64() * 1e3);
        last = s.dmg.clone();
        f.destroy();
        f = arm(&mut s);
        q.flush().unwrap();
    }
    t.sort_by(|a, b| a.total_cmp(b));
    println!(
        "click to frame p50 {:.2} p99 {:.2} ms; frames by moves {frames}; last damage {last:?}",
        t[t.len() / 2],
        t[t.len() - 2]
    );
}
fn s_time() -> u32 {
    let t = rustix::time::clock_gettime(rustix::time::ClockId::Monotonic);
    (t.tv_sec * 1000 + t.tv_nsec / 1_000_000) as u32
}
