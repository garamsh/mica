//! The windows of the X screen, which say where a program's elements are and which of them another
//! window covers.

use x11rb::protocol::xproto::{AtomEnum, ConnectionExt as _, MapState, Window as Id, WindowClass};

use crate::device::Lost;
use crate::x11::screen::Screen;

/// How deep in the windows of a window manager's frame a program's own is looked for.
const FRAME_DEPTH: u32 = 3;
/// The longest title read, in units of four bytes.
const TITLE: u32 = 1024;

/// A part of the screen, which may lie outside its edges.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Area {
    pub x: i32,
    pub y: i32,
    pub width: i32,
    pub height: i32,
}

impl Area {
    /// The part of both, when there is one.
    pub fn within(self, other: Self) -> Option<Self> {
        let (x, y) = (self.x.max(other.x), self.y.max(other.y));
        let right = (self.x.saturating_add(self.width)).min(other.x.saturating_add(other.width));
        let bottom = (self.y.saturating_add(self.height)).min(other.y.saturating_add(other.height));
        (right > x && bottom > y).then(|| Self {
            x,
            y,
            width: right - x,
            height: bottom - y,
        })
    }

    pub fn moved(self, x: i32, y: i32) -> Self {
        Self {
            x: self.x.saturating_add(x),
            y: self.y.saturating_add(y),
            ..self
        }
    }
}

/// A window that is shown.
#[derive(Debug, Clone)]
pub struct Window {
    pub title: String,
    /// The process it says it is of.
    pub process: Option<u32>,
    /// The program's own window.
    pub area: Area,
    /// With what the window manager puts around it.
    pub outer: Area,
}

/// The windows that are shown, the one in front first.
pub fn shown(screen: &Screen) -> Result<Vec<Window>, Lost> {
    let conn = &screen.conn;
    let atom =
        |name: &[u8]| -> Result<u32, Lost> { Ok(conn.intern_atom(false, name)?.reply()?.atom) };
    let (state, title, utf8, process) = (
        atom(b"WM_STATE")?,
        atom(b"_NET_WM_NAME")?,
        atom(b"UTF8_STRING")?,
        atom(b"_NET_WM_PID")?,
    );
    let mut all = Vec::new();
    // The tree has the lowest first. A window may go at any moment, and is then left out.
    for outer in conn
        .query_tree(screen.root)?
        .reply()?
        .children
        .into_iter()
        .rev()
    {
        let Some(outside) = area(screen, outer) else {
            continue;
        };
        let own = managed(screen, outer, state, FRAME_DEPTH).unwrap_or(outer);
        let Some(inside) = area(screen, own) else {
            continue;
        };
        let text = |property: u32, kind: u32| {
            let reply = conn
                .get_property(false, own, property, kind, 0, TITLE)
                .ok()?
                .reply()
                .ok()?;
            (!reply.value.is_empty()).then(|| String::from_utf8_lossy(&reply.value).into_owned())
        };
        all.push(Window {
            title: text(title, utf8)
                .or_else(|| text(AtomEnum::WM_NAME.into(), AtomEnum::ANY.into()))
                .unwrap_or_default(),
            process: conn
                .get_property(false, own, process, AtomEnum::CARDINAL, 0, 1)
                .ok()
                .and_then(|asked| asked.reply().ok()?.value32()?.next()),
            area: inside,
            outer: outside,
        });
    }
    Ok(all)
}

/// Where a window is on the screen, or none when it is not shown.
fn area(screen: &Screen, window: Id) -> Option<Area> {
    let conn = &screen.conn;
    let attributes = conn.get_window_attributes(window).ok()?.reply().ok()?;
    if attributes.map_state != MapState::VIEWABLE || attributes.class == WindowClass::INPUT_ONLY {
        return None;
    }
    let size = conn.get_geometry(window).ok()?.reply().ok()?;
    let at = conn
        .translate_coordinates(window, screen.root, 0, 0)
        .ok()?
        .reply()
        .ok()?;
    Some(Area {
        x: at.dst_x.into(),
        y: at.dst_y.into(),
        width: size.width.into(),
        height: size.height.into(),
    })
}

/// The window that a window manager put into `window`, which it marks.
fn managed(screen: &Screen, window: Id, state: u32, depth: u32) -> Option<Id> {
    let conn = &screen.conn;
    let marked = conn
        .get_property(false, window, state, AtomEnum::ANY, 0, 1)
        .ok()?
        .reply()
        .ok()?;
    if marked.type_ != x11rb::NONE {
        return Some(window);
    }
    if depth == 0 {
        return None;
    }
    let children = conn.query_tree(window).ok()?.reply().ok()?.children;
    children
        .into_iter()
        .find_map(|child| managed(screen, child, state, depth - 1))
}

#[cfg(test)]
mod tests {
    use super::*;

    const fn area(x: i32, y: i32, width: i32, height: i32) -> Area {
        Area {
            x,
            y,
            width,
            height,
        }
    }

    #[test]
    fn the_part_of_both_ends_where_either_ends() {
        let screen = area(0, 0, 100, 80);
        assert_eq!(
            area(-10, 70, 30, 30).within(screen),
            Some(area(0, 70, 20, 10))
        );
        assert_eq!(area(100, 0, 5, 5).within(screen), None);
        let nowhere = area(i32::MIN, i32::MIN, 1, 1);
        assert_eq!(nowhere.within(screen), None);
        assert_eq!(area(i32::MAX, 0, i32::MAX, 5).within(screen), None);
    }
}
