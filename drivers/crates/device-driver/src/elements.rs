//! The elements: the buttons and the text that the screen shows, read again when a program or the screen
//! says that something changed. A thread of its own reads, so that a stop waits for no program.

use std::collections::{HashMap, HashSet, VecDeque};
use std::sync::mpsc::SyncSender;
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::thread;
use std::time::{Duration, Instant};

use prost::Message;
use tokio::sync::Notify;
use tokio::sync::mpsc::{UnboundedReceiver, UnboundedSender, unbounded_channel};
use tokio::task::JoinHandle;
use tokio::time::sleep_until;
use x11rb::connection::Connection;
use x11rb::protocol::Event as ScreenEvent;
use x11rb::protocol::damage::{ConnectionExt as _, Damage, ReportLevel};
use x11rb::protocol::xfixes::ConnectionExt as _;

use crate::accessibility::{Ask, Bus, Element, Reading, Shown, lost};
use crate::device::{Device, Lost, Observed, Step, connect};
use crate::host::Input;
use crate::messages::driver::{Open, applied, driver_event, perform, ready};
use crate::messages::elements::{Applied, Description, Node, Tree, action::Action};
use crate::messages::monitor::Rect;
use crate::windows::{Area, shown};
use crate::x11::screen::Screen;

/// The most nodes and bytes a tree has.
const MAX_NODES: usize = 4096;
const MAX_BYTES: usize = 1_000_000;
/// What a node takes in a tree beside its own bytes: its field and its length.
const AROUND_NODE: usize = 6;
/// How long the nodes of a tree can be named.
const NAMED: Duration = Duration::from_secs(120);

/// How much longer than a reading took the programs then have for themselves, and the least of it.
const REST: u32 = 4;
const LEAST_REST: Duration = Duration::from_millis(50);
/// How long after the last change everything is read once more, since a program may tell its elements'
/// new places after it drew them.
const SETTLED: Duration = Duration::from_millis(250);
/// How often a running action looks whether it is done.
const LOOK: Duration = Duration::from_millis(1);

/// What the thread that reads is asked.
enum Command {
    Watch(bool),
    /// Something may have changed.
    Changed,
    /// The next tree begins from here, and is told whatever it holds.
    Anew(u64),
    Act(u64, Arc<Element>, Ask),
}

/// A tree that was read.
struct Read {
    /// The number of the latest `Anew` before it began.
    anew: u64,
    begun: Instant,
    tree: Tree,
    elements: Vec<Arc<Element>>,
}

/// What the thread that reads hands over.
#[derive(Default)]
struct Found {
    read: Option<Read>,
    /// The action that was last done, and what came of it.
    acted: Option<(u64, Result<(), String>)>,
}

fn locked(found: &Mutex<Found>) -> MutexGuard<'_, Found> {
    found.lock().unwrap_or_else(PoisonError::into_inner)
}

impl Found {
    /// Keeps what came of an action, unless that of a later one waits.
    fn done(&mut self, id: u64, done: Result<(), String>) {
        if self.acted.as_ref().is_none_or(|(waits, _)| *waits < id) {
            self.acted = Some((id, done));
        }
    }
}

/// Whether a tree and the elements of its nodes are those of another.
fn same(last: &(Tree, Vec<Arc<Element>>), tree: &Tree, elements: &[Arc<Element>]) -> bool {
    last.0.nodes == tree.nodes && last.0.cut == tree.cut && last.1 == elements
}

/// A tree the host was told, whose nodes it may name.
struct Told {
    sequence: u64,
    at: Instant,
    elements: Vec<Arc<Element>>,
}

pub struct Elements {
    screen: Screen,
    damage: Option<Damage>,
    commands: UnboundedSender<Command>,
    found: Arc<Mutex<Found>>,
    /// The tree that was told last, so the same one is not told again.
    last: Option<(Tree, Vec<Arc<Element>>)>,
    told: VecDeque<Told>,
    anew: u64,
    /// The tree is told although it says nothing new.
    wanted: bool,
    answers: u64,
    /// The tree being told.
    telling: Vec<Arc<Element>>,
    acts: u64,
}

impl Elements {
    pub fn new(screen: Screen, inputs: SyncSender<Input>) -> Result<Self, Lost> {
        screen.needs(x11rb::protocol::damage::X11_EXTENSION_NAME)?;
        screen.needs(x11rb::protocol::xfixes::X11_EXTENSION_NAME)?;
        screen.conn.xfixes_query_version(5, 0)?.reply()?;
        screen.conn.damage_query_version(1, 1)?.reply()?;
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .map_err(lost)?;
        let bus = connect(|| runtime.block_on(Bus::connect())).map_err(lost)?;
        let (commands, asked) = unbounded_channel();
        let found = Arc::new(Mutex::new(Found::default()));
        let reader = Reader {
            bus,
            screen: screen.clone(),
            found: found.clone(),
            inputs: inputs.clone(),
            anew: 0,
        };
        thread::spawn(move || {
            let over = runtime.block_on(reader.run(asked));
            inputs.send(Input::Broken(over)).ok();
        });
        Ok(Self {
            screen,
            damage: None,
            commands,
            found,
            last: None,
            told: VecDeque::new(),
            anew: 0,
            wanted: false,
            answers: 0,
            telling: Vec::new(),
            acts: 0,
        })
    }

    fn ask(&self, command: Command) -> Result<(), Lost> {
        self.commands
            .send(command)
            .map_err(|_| lost("nobody reads it"))
    }

    /// Has a tree be read that begins from now.
    fn read_anew(&mut self) -> Result<(), Lost> {
        self.anew += 1;
        self.wanted = true;
        self.ask(Command::Anew(self.anew))
    }

    /// The element of a node of a tree that was told, and what is to be done to it.
    fn asked(&self, action: &perform::Action) -> Result<(Arc<Element>, Ask), String> {
        let perform::Action::Elements(on) = action else {
            return Err("the elements do not take the action".into());
        };
        let action = on.action.as_ref();
        let ask = match action.and_then(|a| a.action.as_ref()) {
            Some(Action::Invoke(_)) => Ask::Invoke,
            Some(Action::Focus(_)) => Ask::Focus,
            Some(Action::SetValue(set)) => Ask::SetValue(set.value.clone()),
            None => return Err("the action is empty".into()),
        };
        let told = self
            .told
            .iter()
            .find(|told| told.sequence == on.tree)
            .ok_or("the tree is not known, or no longer")?;
        action
            .and_then(|a| (a.node as usize).checked_sub(1))
            .and_then(|at| told.elements.get(at))
            .map(|element| (element.clone(), ask))
            .ok_or_else(|| "the tree has no such node".into())
    }
}

impl Device for Elements {
    fn open(&mut self, _: &Open) -> Result<Result<ready::Description, String>, Lost> {
        self.told.clear();
        Ok(Ok(ready::Description::Elements(Description {
            max_nodes: MAX_NODES as u32,
        })))
    }

    fn step(&mut self, action: &perform::Action, at: &mut usize) -> Result<Step, Lost> {
        if *at == 0 {
            let (element, ask) = match self.asked(action) {
                Ok(asked) => asked,
                Err(why) => return Ok(Step::Failed(why)),
            };
            *at = 1;
            self.acts += 1;
            self.ask(Command::Act(self.acts, element, ask))?;
        }
        let acted = locked(&self.found)
            .acted
            .take_if(|(id, _)| *id == self.acts);
        let applied = applied::Applied::Elements(Applied {});
        Ok(match acted {
            Some((_, Ok(()))) => {
                self.read_anew()?;
                Step::Done(applied)
            }
            Some((_, Err(why))) => Step::Failed(why),
            None => Step::More(applied, LOOK),
        })
    }

    fn settle(&mut self) -> Result<(), Lost> {
        Ok(())
    }

    fn neutral(&mut self) -> Result<(), Lost> {
        Ok(())
    }

    fn holds(&self) -> bool {
        false
    }

    fn watch(&mut self, on: bool) -> Result<(), Lost> {
        let conn = &self.screen.conn;
        if let Some(damage) = self.damage.take() {
            conn.damage_destroy(damage)?;
        }
        if on {
            let damage = conn.generate_id()?;
            conn.damage_create(damage, self.screen.root, ReportLevel::NON_EMPTY)?
                .check()?;
            self.damage = Some(damage);
        }
        conn.flush()?;
        self.last = None;
        self.answers = 0;
        self.ask(Command::Watch(on))?;
        if on { self.read_anew() } else { Ok(()) }
    }

    fn send_whole(&mut self, id: u64) {
        if self.damage.is_some() {
            self.answers = id;
            // A reader that is gone is told by its own end.
            self.read_anew().ok();
        }
    }

    fn event(&mut self, event: &ScreenEvent, _: Instant) -> Result<(), Lost> {
        if let (ScreenEvent::DamageNotify(part), Some(damage)) = (event, self.damage)
            && part.damage == damage
        {
            // What changes from here on is told anew.
            self.screen
                .conn
                .damage_subtract(damage, x11rb::NONE, x11rb::NONE)?;
            self.screen.conn.flush()?;
            self.ask(Command::Changed)?;
        }
        Ok(())
    }

    fn observe(&mut self, _: Instant) -> Result<(Option<Observed>, Option<Instant>), Lost> {
        // A reading that began before the latest action does not show what it did.
        let read = locked(&self.found).read.take();
        let Some(mut read) = read.filter(|read| self.damage.is_some() && read.anew == self.anew)
        else {
            return Ok((None, None));
        };
        let last = self.last.as_ref();
        if !self.wanted && last.is_some_and(|last| same(last, &read.tree, &read.elements)) {
            return Ok((None, None));
        }
        self.wanted = false;
        self.last = Some((read.tree.clone(), read.elements.clone()));
        read.tree.read_ns = read.begun.elapsed().as_nanos() as u64;
        self.telling = read.elements;
        let observed = Observed {
            answers: std::mem::take(&mut self.answers),
            ..Observed::now(driver_event::Event::Tree(read.tree))
        };
        Ok((Some(observed), None))
    }

    fn told(&mut self, sequence: u64) {
        let at = Instant::now();
        while self.told.front().is_some_and(|told| told.at + NAMED < at) {
            self.told.pop_front();
        }
        self.told.push_back(Told {
            sequence,
            at,
            elements: std::mem::take(&mut self.telling),
        });
    }
}

/// The thread that reads.
struct Reader {
    bus: Bus,
    screen: Screen,
    found: Arc<Mutex<Found>>,
    inputs: SyncSender<Input>,
    anew: u64,
}

/// When the elements are read again.
#[derive(Default)]
struct Due {
    /// As soon as the programs have rested.
    changed: bool,
    /// Whether they rested or not.
    now: bool,
    /// Once more after the last change.
    settled: Option<Instant>,
    rested: Option<Instant>,
    /// Once more for the programs that did not answer.
    silent: Silent,
}

/// How long a program that did not answer is left unasked, the first time and at most.
const FIRST_WAIT: Duration = Duration::from_secs(1);
const LONGEST_WAIT: Duration = Duration::from_secs(60);

/// The programs that did not answer, each with when it was last asked and how long it is left.
#[derive(Default)]
struct Silent {
    waits: HashMap<String, (Instant, Duration)>,
    /// Those that told of themselves since they were last asked.
    told: HashSet<String>,
}

impl Silent {
    /// When it is asked again. One that told of itself may be alive, and is left the shortest wait alone.
    fn until(&self, program: &str, (asked, wait): (Instant, Duration)) -> Instant {
        let told = self.told.contains(program);
        asked + if told { FIRST_WAIT } else { wait }
    }

    /// A reading begins `at`. Those that are not asked in it.
    fn begin(&mut self, at: Instant) -> HashSet<String> {
        let waiting = self.waits.iter();
        let waiting = waiting.filter(|(program, wait)| self.until(program, **wait) > at);
        let unasked: HashSet<String> = waiting.map(|(program, _)| program.clone()).collect();
        self.told.retain(|program| unasked.contains(program));
        unasked
    }

    /// A reading ended `at`, in which `silent` did not answer and `unasked` were not asked. Any other
    /// answered or is gone, and is forgotten.
    fn read(&mut self, at: Instant, silent: &[String], unasked: &[String]) {
        self.waits
            .retain(|program, _| silent.contains(program) || unasked.contains(program));
        for program in silent {
            let before = self.waits.get(program);
            let wait = before.map_or(FIRST_WAIT, |(_, wait)| (*wait * 2).min(LONGEST_WAIT));
            self.waits.insert(program.clone(), (at, wait));
        }
    }

    /// When the next of them is asked again.
    fn next(&self) -> Option<Instant> {
        let waits = self.waits.iter();
        waits
            .map(|(program, wait)| self.until(program, *wait))
            .min()
    }
}

impl Due {
    fn change(&mut self, at: Instant) {
        self.changed = true;
        self.settled = Some(at + SETTLED);
    }

    fn next(&self) -> Option<Instant> {
        let rested = self.rested.unwrap_or_else(Instant::now);
        if self.now {
            Some(Instant::now())
        } else if self.changed {
            Some(rested)
        } else {
            let next = [self.settled, self.silent.next()];
            next.into_iter().flatten().min().map(|at| at.max(rested))
        }
    }

    /// A reading begins.
    fn begin(&mut self, at: Instant) {
        self.now = false;
        self.changed = false;
        self.settled = self.settled.filter(|settled| *settled > at);
    }

    /// The reading that took so long ended.
    fn rest(&mut self, at: Instant, took: Duration) {
        self.rested = Some(at + (took * REST).max(LEAST_REST));
    }
}

async fn at(when: Option<Instant>) {
    match when {
        Some(when) => sleep_until(when.into()).await,
        None => std::future::pending().await,
    }
}

type Outcome = Result<(Reading, Instant), Lost>;

async fn ended(reading: &mut Option<JoinHandle<Outcome>>) -> Outcome {
    match reading {
        Some(reading) => reading.await.unwrap_or_else(|e| Err(lost(e))),
        None => std::future::pending().await,
    }
}

impl Reader {
    /// Reads and acts until the bus is gone or nobody asks.
    async fn run(mut self, mut asked: UnboundedReceiver<Command>) -> Lost {
        let changed = Arc::new(Notify::new());
        let told = Arc::new(Mutex::new(HashSet::new()));
        let mut events = match self.bus.events(changed.clone(), told.clone()).await {
            Ok(events) => tokio::spawn(events),
            Err(error) => return lost(error),
        };
        let mut watched = false;
        let mut due = Due::default();
        let mut reading: Option<JoinHandle<Outcome>> = None;
        loop {
            let next = if watched && reading.is_none() {
                due.next()
            } else {
                None
            };
            tokio::select! {
                command = asked.recv() => match command {
                    Some(Command::Watch(on)) => {
                        if on != watched && let Err(error) = self.bus.listen(on).await {
                            return lost(error);
                        }
                        watched = on;
                        due = Due::default();
                    }
                    Some(Command::Changed) => due.change(Instant::now()),
                    Some(Command::Anew(anew)) => {
                        self.anew = anew;
                        // One that began before does not count.
                        if let Some(before) = reading.take() {
                            before.abort();
                        }
                        due.now = true;
                        due.settled = Some(Instant::now() + SETTLED);
                    }
                    Some(Command::Act(id, element, ask)) => self.act(id, element, ask),
                    None => return lost("nobody asks"),
                },
                () = changed.notified() => {
                    due.change(Instant::now());
                    let mut told = told.lock().unwrap_or_else(PoisonError::into_inner);
                    due.silent.told.extend(told.drain());
                }
                _ = &mut events => return lost("it ended"),
                () = at(next) => {
                    let now = Instant::now();
                    due.begin(now);
                    reading = Some(self.read(due.silent.begin(now)));
                }
                read = ended(&mut reading) => {
                    reading = None;
                    match read {
                        Ok((read, begun)) => {
                            let now = Instant::now();
                            due.silent.read(now, &read.silent, &read.unasked);
                            // The time waited for a program that did not answer is no cost to the others.
                            due.rest(now, read.busy);
                            let (tree, elements) = tree(read);
                            locked(&self.found).read = Some(Read { anew: self.anew, begun, tree, elements });
                            self.inputs.send(Input::Woken).ok();
                        }
                        Err(error) => return error,
                    }
                }
            }
        }
    }

    fn read(&self, not: HashSet<String>) -> JoinHandle<Outcome> {
        let (bus, screen) = (self.bus.clone(), self.screen.clone());
        tokio::spawn(async move {
            let begun = Instant::now();
            let (width, height) = screen.size()?;
            let whole = Area {
                x: 0,
                y: 0,
                width: width as i32,
                height: height as i32,
            };
            let windows = shown(&screen)?;
            let read = bus.read(&windows, whole, &not).await.map_err(lost)?;
            Ok((read, begun))
        })
    }

    fn act(&self, id: u64, element: Arc<Element>, ask: Ask) {
        let (bus, found, inputs) = (self.bus.clone(), self.found.clone(), self.inputs.clone());
        tokio::spawn(async move {
            let done = bus.act(&element, ask).await;
            locked(&found).done(id, done);
            inputs.send(Input::Woken).ok();
        });
    }
}

/// The tree of a reading, and the element of each of its nodes in their order.
fn tree(read: Reading) -> (Tree, Vec<Arc<Element>>) {
    let mut making = Making {
        tree: Tree {
            nodes: Vec::new(),
            cut: read.cut,
            read_ns: 0,
        },
        elements: Vec::new(),
        bytes: 0,
    };
    for window in read.windows {
        making.add(window, 0);
    }
    (making.tree, making.elements)
}

struct Making {
    tree: Tree,
    elements: Vec<Arc<Element>>,
    bytes: usize,
}

impl Making {
    fn add(&mut self, shown: Shown, parent: u32) {
        let id = self.elements.len() as u32 + 1;
        let node = Node {
            id,
            parent,
            role: shown.role.into(),
            name: shown.name,
            value: shown.value,
            bounds: shown.area.and_then(rect),
            focused: shown.focused,
            disabled: shown.disabled,
        };
        let bytes = self.bytes + node.encoded_len() + AROUND_NODE;
        if self.elements.len() == MAX_NODES || bytes + AROUND_TREE > MAX_BYTES {
            self.tree.cut = true;
            return;
        }
        self.bytes = bytes;
        self.tree.nodes.push(node);
        self.elements.push(shown.element);
        for child in shown.children {
            self.add(child, id);
        }
    }
}

/// What a tree takes beside its nodes.
const AROUND_TREE: usize = 16;

/// An area as the contract has it, when it is on the screen.
fn rect(area: Area) -> Option<Rect> {
    Some(Rect {
        x: area.x.try_into().ok()?,
        y: area.y.try_into().ok()?,
        width: area.width.try_into().ok()?,
        height: area.height.try_into().ok()?,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_tree_of_other_elements_that_looks_the_same_is_another_tree() {
        let tree = Tree {
            nodes: vec![Node {
                id: 1,
                role: "button".into(),
                ..Node::default()
            }],
            cut: false,
            read_ns: 0,
        };
        let button = |path| vec![Arc::new(Element::at(":1.1", path))];
        let last = (tree.clone(), button("/before"));
        assert!(same(&last, &tree, &button("/before")));
        assert!(!same(&last, &tree, &button("/after")));
    }

    #[test]
    fn a_silent_program_is_asked_again_later_each_time_by_itself() {
        let start = Instant::now();
        let second = Duration::from_secs(1);
        let (one, other) = ("one".to_string(), "other".to_string());
        let mut due = Due::default();
        due.silent.read(start, std::slice::from_ref(&one), &[]);
        assert_eq!(due.next(), Some(start + second));
        assert_eq!(due.silent.begin(start), HashSet::from([one.clone()]));
        assert!(due.silent.begin(start + second).is_empty());

        // A reading for another reason leaves its time as it was.
        due.silent.read(start, &[], std::slice::from_ref(&one));
        assert_eq!(due.next(), Some(start + second));

        let mut at = start + second;
        for wait in [2, 4, 8, 16, 32, 60, 60] {
            due.silent.read(at, std::slice::from_ref(&one), &[]);
            assert_eq!(due.next(), Some(at + second * wait));
            at += second * wait;
        }

        due.silent
            .read(at, std::slice::from_ref(&other), std::slice::from_ref(&one));
        assert_eq!(due.silent.waits[&other].1, second);
        assert_eq!(due.silent.waits[&one].1, second * 60);

        due.silent.read(at, &[], &[]);
        assert_eq!(due.next(), None, "one that answered is forgotten");
    }

    #[test]
    fn a_silent_program_that_tells_of_itself_is_asked_a_second_after_it_was_last() {
        let start = Instant::now();
        let second = Duration::from_secs(1);
        let one = "one".to_string();
        let mut silent = Silent::default();
        silent.read(start, std::slice::from_ref(&one), &[]);
        silent.read(start, std::slice::from_ref(&one), &[]);
        silent.read(start, std::slice::from_ref(&one), &[]);
        assert_eq!(silent.next(), Some(start + second * 4));

        // However often it tells, it is not asked sooner.
        silent.told.insert(one.clone());
        silent.told.insert(one.clone());
        assert_eq!(silent.next(), Some(start + second));
        assert_eq!(silent.begin(start), HashSet::from([one.clone()]));
        assert!(silent.begin(start + second).is_empty());

        // It did not answer: the wait has doubled, and what it told before it was asked is spent.
        silent.read(start + second, std::slice::from_ref(&one), &[]);
        assert_eq!(silent.next(), Some(start + second * 9));

        // What it tells while it is asked counts.
        silent.told.insert(one.clone());
        silent.read(start + second * 9, std::slice::from_ref(&one), &[]);
        assert_eq!(silent.next(), Some(start + second * 10));
    }

    #[test]
    fn an_action_that_ended_late_leaves_the_outcome_of_a_later_one() {
        let mut found = Found::default();
        found.done(2, Ok(()));
        found.done(1, Err("late".into()));
        assert_eq!(found.acted, Some((2, Ok(()))));
        found.done(3, Ok(()));
        assert_eq!(found.acted, Some((3, Ok(()))));
    }
}
