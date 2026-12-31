//! What the programs of a computer say of their elements, over AT-SPI on the bus that
//! `AT_SPI_BUS_ADDRESS` names.

use std::collections::{HashMap, HashSet};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use futures_util::future::{BoxFuture, join_all};
use futures_util::{FutureExt, StreamExt};
use tokio::sync::{Notify, Semaphore};
use tokio::time::{Instant, sleep, timeout_at};
use zbus::export::serde::Serialize;
use zbus::message::Type as MessageType;
use zbus::wire::{DynamicDeserialize, DynamicType};
use zbus::{Connection, MatchRule, MessageStream, OwnedObjectPath, OwnedVariant, connection};

use crate::device::Lost;
use crate::windows::{Area, Window};

const REGISTRY: &str = "org.a11y.atspi.Registry";
const ROOT: &str = "/org/a11y/atspi/accessible/root";
const ACCESSIBLE: &str = "org.a11y.atspi.Accessible";
const ACTION: &str = "org.a11y.atspi.Action";
const APPLICATION: &str = "org.a11y.atspi.Application";
const COMPONENT: &str = "org.a11y.atspi.Component";
const EDITABLE: &str = "org.a11y.atspi.EditableText";
const TEXT: &str = "org.a11y.atspi.Text";
const VALUE: &str = "org.a11y.atspi.Value";
const PROPERTIES: &str = "org.freedesktop.DBus.Properties";
const EVENTS: [&str; 2] = ["org.a11y.atspi.Event.Object", "org.a11y.atspi.Event.Window"];
/// What programs are asked to tell while somebody watches.
const TELL: [&str; 7] = [
    "object:children-changed",
    "object:property-change",
    "object:state-changed",
    "object:text-changed",
    "object:bounds-changed",
    "object:visible-data-changed",
    "window:",
];

/// How long a program may take for one answer. One that takes longer is left out of the reading.
const ANSWER: Duration = Duration::from_millis(500);
/// How long a whole reading may take.
const READING: Duration = Duration::from_secs(2);
/// How long a program may take to do an action, which may be the start of another program.
const ACT: Duration = Duration::from_secs(5);
/// How often a program that says that an element does nothing is asked, and how long after each time.
const GATHERED: usize = 20;
const AGAIN: Duration = Duration::from_millis(50);
/// How many questions wait for their answers at a time.
const AT_ONCE: usize = 64;
/// How many elements are asked in one reading whether they are shown, how many of those are read, and
/// how deep they lie.
const ASKED: usize = 20_000;
const READ: usize = 8192;
const DEPTH: usize = 200;
/// The longest name or value, in bytes and in the characters that are asked for.
pub const LONGEST: usize = 4096;

/// The names a program gives the act that a click does. Others, such as that of a menu, are not it.
const CLICKS: [&str; 16] = [
    "click",
    "press",
    "activate",
    "jump",
    "open",
    "toggle",
    "check",
    "uncheck",
    "select",
    "switch",
    "cycle",
    "expand",
    "collapse",
    "clickAncestor",
    "click ancestor",
    "do default",
];

/// The mark in a text of something that is no text.
const EMBEDDED: char = '\u{fffc}';

/// The coordinates a place is told in.
const ON_SCREEN: u32 = 0;
const IN_WINDOW: u32 = 1;

const EDITABLE_STATE: u32 = 7;
const CHECKED: u32 = 4;
const FOCUSABLE: u32 = 11;
const FOCUSED: u32 = 12;
const ICONIFIED: u32 = 15;
const SENSITIVE: u32 = 24;
const SHOWING: u32 = 25;
const INDETERMINATE: u32 = 32;
const CHECKABLE: u32 = 41;

const FILLER: u32 = 20;
const SCROLL_PANE: u32 = 49;
const VIEWPORT: u32 = 68;
const PASSWORD: u32 = 40;

/// The WAI-ARIA role of a role of AT-SPI, or none for one that only arranges others.
fn aria(role: u32) -> &'static str {
    match role {
        2 => "alert",
        7 => "checkbox",
        8 => "menuitemcheckbox",
        10 | 57 => "columnheader",
        11 => "combobox",
        16 | 9 | 19 | 22 => "dialog",
        27 | 26 => "img",
        31 | 121 => "list",
        98 => "listbox",
        32 => "listitem",
        33 | 41 => "menu",
        34 => "menubar",
        35 | 59 => "menuitem",
        37 => "tab",
        38 => "tablist",
        52 => "spinbutton",
        40 | 61 | 77 | 79 | 12 | 60 => "textbox",
        42 => "progressbar",
        43 | 62 | 129 => "button",
        44 => "radio",
        45 => "menuitemradio",
        47 | 58 => "rowheader",
        48 => "scrollbar",
        50 => "separator",
        15 | 51 => "slider",
        54 => "status",
        55 | 66 => "table",
        56 => "cell",
        63 => "toolbar",
        64 => "tooltip",
        65 => "tree",
        69 | 23 => "window",
        73 => "paragraph",
        82 | 92..=96 => "document",
        83 => "heading",
        87 => "form",
        88 => "link",
        90 => "row",
        91 => "treeitem",
        99 => "group",
        101 => "alert",
        103 => "meter",
        105 => "blockquote",
        109 => "article",
        110 => "region",
        111 => "log",
        113 => "math",
        115 => "timer",
        _ => "",
    }
}

type Name = (String, OwnedObjectPath);

/// An element of a program, for as long as the program keeps it.
#[derive(Debug, PartialEq, Eq, Hash)]
pub struct Element {
    program: String,
    path: OwnedObjectPath,
}

#[cfg(test)]
impl Element {
    pub fn at(program: &str, path: &'static str) -> Self {
        Self {
            program: program.into(),
            path: OwnedObjectPath::try_from(path).unwrap(),
        }
    }
}

/// An element that the screen shows, with those in it.
#[derive(Debug, Clone)]
pub struct Shown {
    pub element: Arc<Element>,
    pub role: &'static str,
    pub name: String,
    pub value: String,
    pub area: Option<Area>,
    pub focused: bool,
    pub disabled: bool,
    pub children: Vec<Shown>,
}

/// What a reading found.
#[derive(Debug, Default)]
pub struct Reading {
    /// The windows, the one in front first.
    pub windows: Vec<Shown>,
    /// It is not all that the screen shows: there was more, it was longer, or a program is missing.
    pub cut: bool,
    /// The programs that were asked and did not answer in time.
    pub silent: Vec<String>,
    /// The programs that were left out without being asked.
    pub unasked: Vec<String>,
    /// How long the slowest of those that answered took.
    pub busy: Duration,
}

/// What an action asks of an element.
pub enum Ask {
    Invoke,
    Focus,
    SetValue(String),
}

/// The accessibility bus.
#[derive(Clone)]
pub struct Bus {
    connection: Connection,
}

/// The end of the driver, since the bus is of no more use.
pub fn lost(why: impl std::fmt::Display) -> Lost {
    Lost::new(format!("the accessibility bus: {why}"))
}

fn has(state: u64, bit: u32) -> bool {
    state >> bit & 1 == 1
}

/// The text without the marks of what is embedded in it, and no longer than is told.
fn cut(text: &str, was_cut: &AtomicBool) -> String {
    let mut kept: String = text.chars().filter(|c| *c != EMBEDDED).collect();
    if kept.len() > LONGEST {
        let end = (0..=LONGEST).rev().find(|end| kept.is_char_boundary(*end));
        kept.truncate(end.unwrap_or(0));
        was_cut.store(true, Ordering::Relaxed);
    }
    kept
}

/// One program in one reading.
struct Program<'a> {
    bus: &'a Bus,
    reading: &'a Limits,
    /// It did not answer in time, and is asked nothing more.
    silent: AtomicBool,
    /// It tells places within its window, as those of GTK 4 do.
    in_window: bool,
}

/// What one reading may take.
struct Limits {
    until: Instant,
    questions: Semaphore,
    asked: AtomicUsize,
    read: AtomicUsize,
    cut: AtomicBool,
    seen: Mutex<HashSet<Arc<Element>>>,
}

const NOWHERE: Area = Area {
    x: 0,
    y: 0,
    width: 0,
    height: 0,
};

/// What the elements of a window are seen through.
#[derive(Clone, Copy)]
struct View<'a> {
    /// Where the window is, for a program that tells places within it.
    window: Option<Area>,
    /// The part of the screen that shows them.
    clip: Area,
    /// The windows in front of it.
    above: &'a [Area],
}

impl Program<'_> {
    async fn ask<R>(
        &self,
        element: &Element,
        interface: &str,
        method: &str,
        body: &(impl Serialize + DynamicType + Sync),
    ) -> Option<R>
    where
        R: for<'d> DynamicDeserialize<'d>,
    {
        let _turn = self.reading.questions.acquire().await.ok()?;
        let now = Instant::now();
        if self.silent.load(Ordering::Relaxed) || self.reading.over(now) {
            return None;
        }
        let until = self.reading.until.min(now + ANSWER);
        match timeout_at(until, self.bus.call(element, interface, method, body)).await {
            // An element that is gone answers with an error.
            Ok(answer) => answer.ok(),
            Err(_) => {
                if !self.reading.over(Instant::now()) {
                    self.silent.store(true, Ordering::Relaxed);
                }
                None
            }
        }
    }

    async fn property<R: TryFrom<OwnedVariant>>(
        &self,
        element: &Element,
        interface: &str,
        name: &str,
    ) -> Option<R> {
        let value: OwnedVariant = self
            .ask(element, PROPERTIES, "Get", &(interface, name))
            .await?;
        R::try_from(value).ok()
    }

    async fn state(&self, element: &Element) -> Option<u64> {
        let parts: Vec<u32> = self.ask(element, ACCESSIBLE, "GetState", &()).await?;
        Some(
            parts
                .iter()
                .take(2)
                .rev()
                .fold(0, |all, part| all << 32 | u64::from(*part)),
        )
    }

    async fn toolkit(&self, element: &Element) -> Option<String> {
        let attributes: HashMap<String, String> =
            self.ask(element, ACCESSIBLE, "GetAttributes", &()).await?;
        attributes.get("toolkit").cloned()
    }

    async fn area(&self, element: &Element, coordinates: u32) -> Option<Area> {
        let (x, y, width, height): (i32, i32, i32, i32) = self
            .ask(element, COMPONENT, "GetExtents", &(coordinates,))
            .await?;
        Some(Area {
            x,
            y,
            width,
            height,
        })
    }

    /// Where the element is on the screen, when it is told.
    async fn place(
        &self,
        element: &Element,
        toolkit: Option<&str>,
        view: View<'_>,
    ) -> Option<Area> {
        if !self.in_window {
            return self.area(element, ON_SCREEN).await;
        }
        // A page of WebKitGTK in a window of GTK 4 calls this place that on the screen.
        let coordinates = if toolkit == Some("WebKitGTK") {
            ON_SCREEN
        } else {
            IN_WINDOW
        };
        let within = self.area(element, coordinates).await?;
        view.window.map(|window| within.moved(window.x, window.y))
    }

    /// What the element is, by its text, where its name does not say it.
    async fn text(&self, element: &Element) -> String {
        let longest = LONGEST as i32 + 1;
        let length: i32 = self
            .property(element, TEXT, "CharacterCount")
            .await
            .unwrap_or(0);
        if length <= 0 {
            return String::new();
        }
        let text: Option<String> = self
            .ask(element, TEXT, "GetText", &(0, length.min(longest)))
            .await;
        cut(&text.unwrap_or_default(), &self.reading.cut)
    }

    /// Whether an entry of GTK 4 shows its text. One that hides it gives it all the same, and may not say
    /// that it is for a password. What it gives by the character is what it draws.
    async fn shows(&self, element: &Element, text: &str) -> bool {
        const CHARACTER: u32 = 0;
        let Some(first) = text.chars().next() else {
            return true;
        };
        let drawn: Option<(String, i32, i32)> = self
            .ask(element, TEXT, "GetStringAtOffset", &(0, CHARACTER))
            .await;
        drawn.is_some_and(|(drawn, ..)| drawn.starts_with([first, EMBEDDED]))
    }

    async fn value(
        &self,
        element: &Element,
        role: u32,
        state: u64,
        interfaces: &[String],
    ) -> String {
        let has_interface = |name: &str| interfaces.iter().any(|i| i == name);
        if role == PASSWORD {
            return String::new();
        }
        let checks = matches!(
            aria(role),
            "checkbox" | "radio" | "menuitemcheckbox" | "menuitemradio"
        );
        if checks || has(state, CHECKABLE) {
            let now = if has(state, INDETERMINATE) {
                "mixed"
            } else if has(state, CHECKED) {
                "true"
            } else {
                "false"
            };
            return now.into();
        }
        if (aria(role) == "textbox" || has(state, EDITABLE_STATE)) && has_interface(TEXT) {
            let text = self.text(element).await;
            let shown = !self.in_window || self.shows(element, &text).await;
            return if shown { text } else { String::new() };
        }
        if has_interface(VALUE) {
            let value: Option<f64> = self.property(element, VALUE, "CurrentValue").await;
            return value.map(|value| value.to_string()).unwrap_or_default();
        }
        String::new()
    }

    /// The elements that `name` shows: itself, or those in it where it only arranges them.
    fn shown<'s>(&'s self, name: Name, view: View<'s>, depth: usize) -> BoxFuture<'s, Vec<Shown>> {
        async move {
            let element = Arc::new(Element {
                program: name.0,
                path: name.1,
            });
            let new = self.reading.seen().insert(element.clone());
            if !new || element.path.as_str().ends_with("/null") {
                return Vec::new();
            }
            let limits = self.reading;
            if depth == DEPTH || !limits.takes(&limits.asked, ASKED) {
                limits.cut.store(true, Ordering::Relaxed);
                return Vec::new();
            }
            let (state, role) = tokio::join!(
                self.state(&element),
                self.ask::<u32>(&element, ACCESSIBLE, "GetRole", &())
            );
            let (Some(state), Some(role)) = (state, role) else {
                return Vec::new();
            };
            // WebKitGTK does not mark the two elements around a page as shown, nor GTK 3 a viewport that
            // was scrolled. What is in them says for itself whether it is.
            let around = matches!(role, FILLER | SCROLL_PANE | VIEWPORT);
            if !has(state, SHOWING) && !around {
                return Vec::new();
            }
            // A browser gives its pages once one of its windows is asked for this.
            let toolkit = if self.in_window || depth == 0 || !has(state, SHOWING) {
                self.toolkit(&element).await
            } else {
                None
            };
            let shown = has(state, SHOWING) || role == VIEWPORT;
            if !shown && toolkit.as_deref() != Some("WebKitGTK") {
                return Vec::new();
            }
            if !limits.takes(&limits.read, READ) {
                return Vec::new();
            }
            let (name, interfaces, children, area) = tokio::join!(
                self.property::<String>(&element, ACCESSIBLE, "Name"),
                self.ask::<Vec<String>>(&element, ACCESSIBLE, "GetInterfaces", &()),
                self.ask::<Vec<Name>>(&element, ACCESSIBLE, "GetChildren", &()),
                self.place(&element, toolkit.as_deref(), view),
            );
            let interfaces = interfaces.unwrap_or_default();
            let mut name = cut(&name.unwrap_or_default(), &self.reading.cut);
            let value = self.value(&element, role, state, &interfaces).await;
            let aria = aria(role);
            if name.is_empty() && aria != "textbox" && interfaces.iter().any(|i| i == TEXT) {
                name = self.text(&element).await;
            }
            // What is scrolled partly away is told by the part that is left.
            let view = match area {
                Some(area) if role == SCROLL_PANE && has(state, SHOWING) => View {
                    clip: area.within(view.clip).unwrap_or(NOWHERE),
                    ..view
                },
                _ => view,
            };
            let inside = join_all(
                children
                    .unwrap_or_default()
                    .into_iter()
                    .map(|child| self.shown(child, view, depth + 1)),
            )
            .await;
            let mut inside: Vec<Shown> = inside.into_iter().flatten().collect();
            // A browser gives the text of a link or a button once more, as an element in it.
            inside.retain(|one| {
                !(one.role.is_empty()
                    && one.children.is_empty()
                    && !name.is_empty()
                    && one.name == name)
            });
            let area = area.and_then(|area| area.within(view.clip));
            let covered = area.is_some_and(|area| {
                view.above
                    .iter()
                    .any(|above| area.within(*above) == Some(area))
            });
            let says = !aria.is_empty()
                || !name.trim().is_empty()
                || !value.is_empty()
                || has(state, FOCUSABLE);
            let placed = area.is_some() || (self.in_window && view.window.is_none());
            if !says || covered || !placed {
                return inside;
            }
            vec![Shown {
                element,
                role: aria,
                name,
                value,
                area,
                focused: has(state, FOCUSED),
                disabled: !has(state, SENSITIVE) && has_act(aria),
                children: inside,
            }]
        }
        .boxed()
    }
}

/// Whether a role is of something a person uses, which can be disabled.
fn has_act(role: &str) -> bool {
    matches!(
        role,
        "button"
            | "checkbox"
            | "combobox"
            | "link"
            | "listbox"
            | "menuitem"
            | "menuitemcheckbox"
            | "menuitemradio"
            | "radio"
            | "slider"
            | "spinbutton"
            | "tab"
            | "textbox"
            | "treeitem"
    )
}

impl Limits {
    /// Whether the time is over, which leaves out what was not read.
    fn over(&self, now: Instant) -> bool {
        let over = now >= self.until;
        self.cut.fetch_or(over, Ordering::Relaxed);
        over
    }

    /// Counts one more element, and answers false when there were too many.
    fn takes(&self, count: &AtomicUsize, most: usize) -> bool {
        let takes = count.fetch_add(1, Ordering::Relaxed) < most;
        self.cut.fetch_or(!takes, Ordering::Relaxed);
        takes
    }

    fn seen(&self) -> std::sync::MutexGuard<'_, HashSet<Arc<Element>>> {
        self.seen.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

impl Bus {
    /// Joins the bus, once its registry answers.
    pub async fn connect() -> Result<Self, zbus::Error> {
        let address = std::env::var("AT_SPI_BUS_ADDRESS")
            .map_err(|_| zbus::Error::Failure("AT_SPI_BUS_ADDRESS is not set".into()))?;
        let connection = connection::Builder::address(address.as_str())
            .build()
            .await?;
        let bus = Self { connection };
        let _: Vec<Name> = bus
            .call(&registry()?, ACCESSIBLE, "GetChildren", &())
            .await?;
        Ok(bus)
    }

    async fn call<R>(
        &self,
        element: &Element,
        interface: &str,
        method: &str,
        body: &(impl Serialize + DynamicType + Sync),
    ) -> zbus::Result<R>
    where
        R: for<'d> DynamicDeserialize<'d>,
    {
        self.connection
            .call_method(
                Some(element.program.as_str()),
                &element.path,
                Some(interface),
                method,
                body,
            )
            .await?
            .body()
            .deserialize()
    }

    /// Tells `changed` when a program tells of its elements and windows, puts its name in `told`, and
    /// ends with the bus.
    pub async fn events(
        &self,
        changed: Arc<Notify>,
        told: Arc<Mutex<HashSet<String>>>,
    ) -> Result<impl Future<Output = ()> + Send + use<>, zbus::Error> {
        let mut streams = Vec::new();
        for interface in EVENTS {
            let rule = MatchRule::builder()
                .msg_type(MessageType::Signal)
                .interface(interface)
                .build()?;
            streams.push(MessageStream::for_match_rule(rule, &self.connection, None).await?);
        }
        // Nothing else comes from the bus while an event waits, so they are taken by a task of its own.
        let mut events = futures_util::stream::select_all(streams);
        Ok(async move {
            while let Some(event) = events.next().await {
                if let Ok(event) = event
                    && let Some(program) = event.header().sender()
                {
                    let mut told = told.lock().unwrap_or_else(PoisonError::into_inner);
                    told.insert(program.to_string());
                }
                changed.notify_one()
            }
        })
    }

    /// Has the programs tell what changes, or stop.
    pub async fn listen(&self, on: bool) -> Result<(), zbus::Error> {
        let method = if on {
            "RegisterEvent"
        } else {
            "DeregisterEvent"
        };
        let registry = Element {
            program: REGISTRY.into(),
            path: "/org/a11y/atspi/registry".try_into()?,
        };
        for event in TELL {
            self.call::<()>(&registry, REGISTRY, method, &(event,))
                .await?;
        }
        Ok(())
    }

    /// Reads what the screen shows. `windows` are those of the screen, the one in front first. The
    /// programs in `not` are not asked.
    pub async fn read(
        &self,
        windows: &[Window],
        screen: Area,
        not: &HashSet<String>,
    ) -> Result<Reading, zbus::Error> {
        let limits = Limits {
            until: Instant::now() + READING,
            questions: Semaphore::new(AT_ONCE),
            asked: AtomicUsize::new(0),
            read: AtomicUsize::new(0),
            cut: AtomicBool::new(false),
            seen: Mutex::default(),
        };
        let programs: Vec<Name> = self
            .call(&registry()?, ACCESSIBLE, "GetChildren", &())
            .await?;
        let (unasked, programs): (Vec<Name>, Vec<Name>) = programs
            .into_iter()
            .partition(|program| not.contains(&program.0));
        let limits = &limits;
        let read = programs.into_iter().map(|program| async move {
            let (name, begun) = (program.0.clone(), Instant::now());
            let shown = self.program(program, limits, windows, screen).await;
            (name, shown, begun.elapsed())
        });
        let (mut all, mut silent, mut busy) = (Vec::new(), Vec::new(), Duration::ZERO);
        for (name, shown, took) in join_all(read).await {
            match shown {
                Some(shown) => {
                    all.extend(shown);
                    busy = busy.max(took);
                }
                None => silent.push(name),
            }
        }
        all.sort_by_key(|(place, _)| *place);
        let missing = !silent.is_empty() || !unasked.is_empty();
        Ok(Reading {
            windows: all.into_iter().flat_map(|(_, shown)| shown).collect(),
            cut: limits.cut.load(Ordering::Relaxed) || missing,
            silent,
            unasked: unasked.into_iter().map(|program| program.0).collect(),
            busy,
        })
    }

    /// The process of a program, as the bus knows it.
    async fn process(&self, root: &Element) -> Option<u32> {
        const BUS: &str = "org.freedesktop.DBus";
        let bus = Element {
            program: BUS.into(),
            path: "/org/freedesktop/DBus".try_into().ok()?,
        };
        self.call(&bus, BUS, "GetConnectionUnixProcessID", &(&root.program,))
            .await
            .ok()
    }

    /// What the windows of a program show, each with its place from the front, or none when it did not
    /// answer in time.
    async fn program(
        &self,
        root: Name,
        limits: &Limits,
        windows: &[Window],
        screen: Area,
    ) -> Option<Vec<(usize, Vec<Shown>)>> {
        let root = Element {
            program: root.0,
            path: root.1,
        };
        let mut program = Program {
            bus: self,
            reading: limits,
            silent: AtomicBool::new(false),
            in_window: false,
        };
        let (process, toolkit, version, own) = tokio::join!(
            self.process(&root),
            program.property::<String>(&root, APPLICATION, "ToolkitName"),
            program.property::<String>(&root, APPLICATION, "Version"),
            program.ask::<Vec<Name>>(&root, ACCESSIBLE, "GetChildren", &()),
        );
        program.in_window = toolkit.as_deref() == Some("GTK")
            && version.is_some_and(|version| version.starts_with("4."));
        let program = &program;
        let read = own
            .unwrap_or_default()
            .into_iter()
            .map(|window| async move {
                let element = Element {
                    program: window.0.clone(),
                    path: window.1.clone(),
                };
                let (state, title, area) = tokio::join!(
                    program.state(&element),
                    program.property::<String>(&element, ACCESSIBLE, "Name"),
                    program.area(&element, ON_SCREEN),
                );
                let (state, area) = (state?, area?);
                if has(state, ICONIFIED) {
                    return None;
                }
                let title = title.unwrap_or_default();
                let place = find(windows, process, &title, area, program.in_window);
                let on_screen = place.map(|place| windows[place].area);
                let above: Vec<Area> = windows[..place.unwrap_or(0)]
                    .iter()
                    .map(|w| w.outer)
                    .collect();
                let view = View {
                    window: on_screen,
                    clip: on_screen.unwrap_or(screen).within(screen)?,
                    above: &above,
                };
                Some((
                    place.unwrap_or(windows.len()),
                    program.shown(window, view, 0).await,
                ))
            });
        let read = join_all(read).await;
        if program.silent.load(Ordering::Relaxed) {
            return None;
        }
        Some(read.into_iter().flatten().collect())
    }

    /// Has a program do something to its element, or says why it did not.
    pub async fn act(&self, element: &Element, ask: Ask) -> Result<(), String> {
        let until = Instant::now() + ACT;
        match timeout_at(until, self.acts(element, ask)).await {
            Ok(Ok(true)) => Ok(()),
            Ok(Ok(false)) => Err("the program did not do it".into()),
            Ok(Err(zbus::Error::MethodError(name, ..))) => {
                Err(format!("the program does not take it: {name}"))
            }
            Ok(Err(error)) => Err(error.to_string()),
            Err(_) => Err("the program did not answer".into()),
        }
    }

    async fn acts(&self, element: &Element, ask: Ask) -> zbus::Result<bool> {
        // A program may complain in its log of being asked for what an element is not.
        let interfaces: Vec<String> = self.call(element, ACCESSIBLE, "GetInterfaces", &()).await?;
        let has = |interface: &str| interfaces.iter().any(|i| i == interface);
        let refused = |why: &str| Err(zbus::Error::Failure(why.into()));
        match ask {
            Ask::Invoke if has(ACTION) => {
                // The names in the list itself are in the language of the person.
                let mut all: Vec<(String, String, String)> = Vec::new();
                // Firefox gathers what its elements do once it is first asked, and says none until then.
                for _ in 0..GATHERED {
                    all = self.call(element, ACTION, "GetActions", &()).await?;
                    if !all.is_empty() {
                        break;
                    }
                    sleep(AGAIN).await;
                }
                let mut names = Vec::new();
                for at in 0..all.len() as i32 {
                    let name: String = self.call(element, ACTION, "GetName", &(at,)).await?;
                    if CLICKS.contains(&name.as_str()) {
                        return self.call(element, ACTION, "DoAction", &(at,)).await;
                    }
                    names.push(name);
                }
                refused(&format!(
                    "a click does none of what the element has: {names:?}"
                ))
            }
            Ask::Invoke => refused("the element has nothing that is done to it"),
            Ask::Focus => self.call(element, COMPONENT, "GrabFocus", &()).await,
            Ask::SetValue(value) if has(EDITABLE) => {
                self.call(element, EDITABLE, "SetTextContents", &(value,))
                    .await
            }
            Ask::SetValue(value) => {
                let number = value
                    .parse::<f64>()
                    .ok()
                    .filter(|n| n.is_finite() && has(VALUE));
                let Some(number) = number else {
                    return refused("the element takes no such value");
                };
                let number = zbus::Variant::from(number);
                self.call::<()>(element, PROPERTIES, "Set", &(VALUE, "CurrentValue", number))
                    .await?;
                Ok(true)
            }
        }
    }
}

fn registry() -> Result<Element, zbus::Error> {
    Ok(Element {
        program: REGISTRY.into(),
        path: ROOT.try_into()?,
    })
}

/// Which of the screen's windows is the one a program tells of: that of its place, and of several there
/// the one of its title. A program that does not know its place is found by its size and title. Those that
/// say they are of its process go first.
fn find(
    windows: &[Window],
    process: Option<u32>,
    title: &str,
    area: Area,
    in_window: bool,
) -> Option<usize> {
    let named = |window: &Window| window.title == title;
    let size = |area: Area| (area.width, area.height);
    let there = |window: &Window| {
        if in_window {
            size(window.area) == size(area) && named(window)
        } else {
            window.area == area || window.outer == area
        }
    };
    let own = |window: &Window| window.process == process;
    let first = |fits: &dyn Fn(&Window) -> bool| windows.iter().position(|w| there(w) && fits(w));
    first(&|w| own(w) && named(w))
        .or_else(|| first(&own))
        .or_else(|| first(&named))
        .or_else(|| first(&|_| true))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::net::UnixStream;
    use zbus::{Guid, Message};

    /// How long the second program takes to answer, in milliseconds; `NEVER` for no answer.
    type Delay = Arc<AtomicUsize>;
    const NEVER: usize = usize::MAX;

    /// A registry with the programs `:1.1` and `:1.2`, each with one window.
    async fn programs(delay: usize) -> (Bus, Connection, Delay) {
        let delay = Delay::new(delay.into());
        let (one, other) = UnixStream::pair().unwrap();
        let (bus, server) = tokio::join!(
            connection::Builder::unix_stream(one).p2p().build(),
            connection::Builder::unix_stream(other)
                .server(Guid::generate())
                .p2p()
                .build(),
        );
        let (bus, server) = (bus.unwrap(), server.unwrap());
        let mut asked = MessageStream::from(&server);
        let (answers, late) = (server.clone(), delay.clone());
        tokio::spawn(async move {
            while let Some(Ok(question)) = asked.next().await {
                let (answers, late) = (answers.clone(), late.load(Ordering::Relaxed));
                tokio::spawn(async move { answer(&answers, question, late).await });
            }
        });
        (Bus { connection: bus }, server, delay)
    }

    async fn answer(to: &Connection, question: Message, late: usize) {
        let header = question.header();
        let program = header.destination().unwrap().to_string();
        let path = header.path().unwrap().as_str().to_owned();
        if program == ":1.2" {
            if late == NEVER {
                return;
            }
            sleep(Duration::from_millis(late as u64)).await;
        }
        let at = |program: &str, path: &str| -> Name {
            (program.into(), OwnedObjectPath::try_from(path).unwrap())
        };
        let member = header.member().unwrap().as_str();
        let sent = match (member, path.as_str()) {
            ("GetChildren", ROOT) if program == REGISTRY => {
                to.reply(&header, &vec![at(":1.1", ROOT), at(":1.2", ROOT)])
                    .await
            }
            ("GetChildren", ROOT) => to.reply(&header, &vec![at(&program, "/window")]).await,
            ("GetChildren", _) => to.reply(&header, &Vec::<Name>::new()).await,
            ("GetState", _) => {
                to.reply(&header, &vec![1u32 << SHOWING | 1 << SENSITIVE, 0])
                    .await
            }
            ("GetRole", _) => to.reply(&header, &23u32).await,
            ("GetExtents", _) => to.reply(&header, &(0, 0, 100, 100)).await,
            ("Get", _) => {
                let (_, name): (String, String) = question.body().deserialize().unwrap();
                let value = if name == "Name" { program.as_str() } else { "" };
                to.reply(&header, &zbus::Variant::from(value)).await
            }
            _ => {
                to.reply_error(&header, "org.freedesktop.DBus.Error.UnknownMethod", &"no")
                    .await
            }
        };
        // The reader may be gone by the time of a late answer.
        sent.ok();
    }

    async fn read(bus: &Bus, not: &[&str]) -> (Vec<String>, Reading) {
        let screen = Area {
            x: 0,
            y: 0,
            width: 100,
            height: 100,
        };
        let not = not.iter().map(|program| program.to_string()).collect();
        let read = bus.read(&[], screen, &not).await.unwrap();
        let mut names: Vec<String> = read.windows.iter().map(|w| w.name.clone()).collect();
        names.sort();
        (names, read)
    }

    #[tokio::test]
    async fn a_program_that_never_answers_is_missing_from_a_tree_that_says_so() {
        let (bus, _server, _) = programs(NEVER).await;
        let (names, reading) = read(&bus, &[]).await;
        assert_eq!(names, [":1.1"]);
        assert!(reading.cut);
        assert_eq!(reading.silent, [":1.2"]);
        assert!(reading.busy < ANSWER, "{:?}", reading.busy);

        let begun = Instant::now();
        let (names, reading) = read(&bus, &[":1.2"]).await;
        assert_eq!(names, [":1.1"]);
        assert!(reading.cut, "it is missing whether it was asked or not");
        assert_eq!(reading.unasked, [":1.2"]);
        assert!(begun.elapsed() < ANSWER, "{:?}", begun.elapsed());
    }

    #[tokio::test]
    async fn an_event_is_told_with_the_program_that_sent_it() {
        let (bus, server, _) = programs(0).await;
        let changed = Arc::new(Notify::new());
        let told = Arc::new(Mutex::new(HashSet::new()));
        let events = bus.events(changed.clone(), told.clone()).await.unwrap();
        tokio::spawn(events);
        let event = Message::signal("/window", "org.a11y.atspi.Event.Object", "StateChanged")
            .sender(":1.2")
            .build(&())
            .unwrap();
        server.send(&event).await.unwrap();
        changed.notified().await;
        assert_eq!(*told.lock().unwrap(), HashSet::from([":1.2".to_string()]));
    }

    #[tokio::test]
    async fn a_program_that_answers_late_is_read_once_it_answers_in_time() {
        let (bus, _server, delay) = programs(2 * ANSWER.as_millis() as usize).await;
        let (names, reading) = read(&bus, &[]).await;
        assert_eq!(names, [":1.1"]);
        assert!(reading.cut);
        assert_eq!(reading.silent, [":1.2"]);

        delay.store(0, Ordering::Relaxed);
        let (names, reading) = read(&bus, &[]).await;
        assert_eq!(names, [":1.1", ":1.2"]);
        assert!(!reading.cut);
        assert!(reading.silent.is_empty());
    }
}
