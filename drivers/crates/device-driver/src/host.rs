//! The driver's one thread. It takes what the host's connections and the screen bring in the order it
//! came, and between two of them does one step of an action, so a stop waits for no more than a step.

use std::collections::VecDeque;
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::mpsc::{Receiver, RecvTimeoutError, SyncSender, TrySendError, sync_channel};
use std::thread;
use std::time::{Duration, Instant};

use x11rb::protocol::Event as ScreenEvent;

use crate::device::{Device, Kind, Lost, Step};
use crate::listen::Stream;
use crate::messages::driver::{
    ActionEnd, ActionProgress, Applied, Channel, DriverEvent, DriverMessage, Fault, HostMessage,
    Open, Outcome, Perform, Ready, StopAnswer, WentNeutral, applied, driver_message, host_message,
    watch,
};
use crate::messages::framed;
use crate::messages::microphone::Sound;

/// How long the first connection of a pair waits for the second.
const PARTNER: Duration = Duration::from_secs(5);
/// The longest silence of the host in which the device goes on holding or doing anything.
const MAX_SILENCE: Duration = Duration::from_secs(2);
/// How many pairs that ended the driver keeps the numbers of.
const KEPT_PAIRS: usize = 8;
/// How many messages wait for a host that does not read; one more ends its pair.
const UNREAD: usize = 1024;
/// How many messages wait before sound is kept back, which the device then leaves out in time.
const LATE: usize = 8;
/// How many actions an event names; of more it names the latest.
const AFTER: usize = 4096;
/// How many inputs are taken before the next step.
const INPUTS: usize = 64;

/// What the driver's thread is told.
pub enum Input {
    /// A connection said which pair it is of. `joined` is told when the pair is complete, and dropped
    /// when the connection is over.
    Join {
        id: u64,
        channel: Channel,
        pair: u64,
        stream: Box<dyn Stream>,
        joined: SyncSender<()>,
    },
    /// A message on the actions connection, and whether its Perform has a field nobody knows.
    Host(u64, Box<HostMessage>, bool),
    /// A StopRequest's epoch.
    Stop(u64, u64),
    /// A connection ended.
    Left(u64),
    Screen(Box<ScreenEvent>),
    /// The device has something new to tell.
    Woken,
    /// The driver cannot go on, with why.
    Broken(Lost),
    /// The guard is gone.
    Close,
}

/// One connection of a pair.
struct Side {
    id: u64,
    stream: Box<dyn Stream>,
    out: SyncSender<Vec<u8>>,
    /// How many messages wait in `out`.
    unread: Arc<AtomicUsize>,
    joined: SyncSender<()>,
}

/// The two connections of one host.
struct Pair {
    number: u64,
    actions: Option<Side>,
    stop: Option<Side>,
    born: Instant,
    open: bool,
    sequence: u64,
    /// The latest actions done since the last event, at most `AFTER`.
    after: VecDeque<u64>,
}

/// An action that has not ended.
struct Running {
    perform: Perform,
    expires: Instant,
    at: usize,
    applied: Option<applied::Applied>,
    /// The sound that came for it since its last step.
    sound: Vec<Sound>,
    resume: Instant,
}

/// The driver of one device.
pub struct Driver {
    kind: Kind,
    device: Box<dyn Device>,
    pair: Option<Pair>,
    ended: VecDeque<u64>,
    epoch: u64,
    /// The device went neutral by itself, and takes no action until a stop.
    deaf: bool,
    heard: Instant,
    running: Option<Running>,
    queue: VecDeque<Running>,
    observe_at: Option<Instant>,
}

fn write(mut stream: Box<dyn Stream>, messages: Receiver<Vec<u8>>, unread: &AtomicUsize) {
    for message in messages {
        if stream.write_all(&message).is_err() {
            break;
        }
        unread.fetch_sub(1, Ordering::Relaxed);
    }
    stream.end();
}

fn earliest(times: impl IntoIterator<Item = Option<Instant>>) -> Option<Instant> {
    times.into_iter().flatten().min()
}

impl Driver {
    pub fn new(kind: Kind, device: Box<dyn Device>) -> Self {
        Self {
            kind,
            device,
            pair: None,
            ended: VecDeque::new(),
            epoch: 0,
            deaf: false,
            heard: Instant::now(),
            running: None,
            queue: VecDeque::new(),
            observe_at: None,
        }
    }

    /// Drives the device until the guard is gone or the driver cannot go on.
    pub fn run(mut self, inputs: &Receiver<Input>) -> Result<(), Lost> {
        let ended = self.serve(inputs);
        // What is held is let go when the screen is still there; the guard does it otherwise.
        self.device.neutral().ok();
        ended
    }

    fn serve(&mut self, inputs: &Receiver<Input>) -> Result<(), Lost> {
        loop {
            let first = match self.next() {
                None => inputs.recv().map_err(|_| RecvTimeoutError::Disconnected),
                Some(at) => inputs.recv_timeout(at.saturating_duration_since(Instant::now())),
            };
            let first = match first {
                Ok(input) => Some(input),
                Err(RecvTimeoutError::Timeout) => None,
                Err(RecvTimeoutError::Disconnected) => {
                    return Err(Lost::new("nobody listens to it"));
                }
            };
            for input in first.into_iter().chain(inputs.try_iter().take(INPUTS)) {
                match input {
                    Input::Broken(why) => return Err(why),
                    Input::Close => return Ok(()),
                    input => self.take(input)?,
                }
            }
            self.tick(Instant::now())?;
            self.act(Instant::now())?;
            self.observe(Instant::now())?;
        }
    }

    /// When something is to be done although nothing comes.
    fn next(&self) -> Option<Instant> {
        let action = match (&self.running, self.queue.is_empty()) {
            (Some(running), _) => Some(running.resume),
            (None, false) => Some(self.heard),
            (None, true) => None,
        };
        let partner = self
            .pair
            .as_ref()
            .filter(|pair| pair.actions.is_none() || pair.stop.is_none())
            .map(|pair| pair.born + PARTNER);
        let silence = self.busy().then(|| self.heard + MAX_SILENCE);
        earliest([action, partner, silence, self.observe_at])
    }

    /// Whether the device holds or does anything for its host.
    fn busy(&self) -> bool {
        !self.deaf && (self.running.is_some() || !self.queue.is_empty() || self.device.holds())
    }

    fn take(&mut self, input: Input) -> Result<(), Lost> {
        let now = Instant::now();
        match input {
            Input::Join {
                id,
                channel,
                pair,
                stream,
                joined,
            } => self.join(id, channel, pair, stream, joined, now),
            Input::Host(id, message, unknown) => {
                if self.is(id, Channel::Actions) {
                    self.heard = now;
                    self.asked(*message, unknown, now)?;
                }
                Ok(())
            }
            Input::Stop(id, epoch) => {
                if self.is(id, Channel::Stop) {
                    self.heard = now;
                    self.stop(epoch)?;
                }
                Ok(())
            }
            Input::Left(id) => {
                if self.is(id, Channel::Actions) || self.is(id, Channel::Stop) {
                    self.drop_pair()?;
                }
                Ok(())
            }
            Input::Screen(event) => self.device.event(&event, now),
            Input::Woken | Input::Broken(_) | Input::Close => Ok(()),
        }
    }

    fn side(&self, channel: Channel) -> Option<&Side> {
        let pair = self.pair.as_ref()?;
        match channel {
            Channel::Actions => pair.actions.as_ref(),
            Channel::Stop => pair.stop.as_ref(),
            Channel::Unspecified => None,
        }
    }

    fn is(&self, id: u64, channel: Channel) -> bool {
        self.side(channel).is_some_and(|side| side.id == id)
    }

    /// Puts a connection in its pair, a new one in place of the pair before it.
    fn join(
        &mut self,
        id: u64,
        channel: Channel,
        number: u64,
        stream: Box<dyn Stream>,
        joined: SyncSender<()>,
        now: Instant,
    ) -> Result<(), Lost> {
        eprintln!("[{}] {}", std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map(|t| t.as_millis()).unwrap_or(0), format_args!("PAIR {number} joined by {channel:?}"));
        if number == 0 || channel == Channel::Unspecified || self.ended.contains(&number) {
            stream.end();
            return Ok(());
        }
        if self.pair.as_ref().is_none_or(|pair| pair.number != number) {
            // The host that was there may be gone without the driver having seen it.
            self.drop_pair()?;
            self.pair = Some(Pair {
                number,
                actions: None,
                stop: None,
                born: now,
                open: false,
                sequence: 0,
                after: VecDeque::new(),
            });
        }
        let Some(pair) = &mut self.pair else {
            return Ok(());
        };
        let place = if channel == Channel::Actions {
            &mut pair.actions
        } else {
            &mut pair.stop
        };
        let writer = stream.another();
        let (None, Ok(writer)) = (&place, writer) else {
            stream.end();
            return Ok(());
        };
        let (out, messages) = sync_channel(UNREAD);
        let unread = Arc::new(AtomicUsize::new(0));
        let waiting = unread.clone();
        thread::spawn(move || write(writer, messages, &waiting));
        *place = Some(Side {
            id,
            stream,
            out,
            unread,
            joined,
        });
        if let (Some(actions), Some(stop)) = (&pair.actions, &pair.stop) {
            self.heard = now;
            for side in [actions, stop] {
                // It fails when the connection ended meanwhile, which Left tells.
                side.joined.try_send(()).ok();
            }
        }
        Ok(())
    }

    /// Ends the pair there is, and has the device let go.
    fn drop_pair(&mut self) -> Result<(), Lost> {
        let Some(pair) = self.pair.take() else {
            return Ok(());
        };
        for side in pair.actions.iter().chain(&pair.stop) {
            side.stream.end();
        }
        self.forget(pair.number)
    }

    fn forget(&mut self, number: u64) -> Result<(), Lost> {
        self.ended.push_back(number);
        if self.ended.len() > KEPT_PAIRS {
            self.ended.pop_front();
        }
        self.device.watch(false)?;
        self.neutral()
    }

    /// Queues bytes for a connection, and answers false when its host does not read.
    fn send(&self, channel: Channel, data: Vec<u8>) -> bool {
        let Some(side) = self.side(channel) else {
            return true;
        };
        // Before it is sent, since the writer counts it off after.
        side.unread.fetch_add(1, Ordering::Relaxed);
        !matches!(side.out.try_send(data), Err(TrySendError::Full(_)))
    }

    /// Whether the host is behind with what it reads.
    fn late(&self) -> bool {
        self.side(Channel::Actions)
            .is_some_and(|side| side.unread.load(Ordering::Relaxed) >= LATE)
    }

    fn say(&mut self, message: driver_message::Message) -> Result<(), Lost> {
        let message = DriverMessage {
            message: Some(message),
        };
        if self.send(Channel::Actions, framed(&message)) {
            return Ok(());
        }
        // The neutral that follows says nothing more to this host.
        self.drop_pair()
    }

    fn end(
        &mut self,
        action: &Running,
        outcome: Outcome,
        applied: Option<applied::Applied>,
        detail: String,
    ) -> Result<(), Lost> {
        self.say(driver_message::Message::ActionEnd(ActionEnd {
            id: action.perform.id,
            outcome: outcome.into(),
            applied: applied.map(|applied| Applied {
                applied: Some(applied),
            }),
            detail,
        }))
    }

    /// Cancels every action and has the device let everything go.
    fn neutral(&mut self) -> Result<(), Lost> {
        let mut running = self.running.take();
        let waiting: Vec<_> = self.queue.drain(..).collect();
        self.device.neutral()?;
        self.settle(running.as_mut())?;
        for mut action in running.into_iter().chain(waiting) {
            let applied = action.applied.take();
            self.end(&action, Outcome::Cancelled, applied, String::new())?;
        }
        Ok(())
    }

    /// Settles the device after the action that ran, whose applied then says all that was done.
    fn settle(&mut self, ran: Option<&mut Running>) -> Result<(), Lost> {
        self.device.settle()?;
        if let (Some(ran), Some(applied)) = (ran, self.device.applied()) {
            ran.applied = Some(applied);
        }
        Ok(())
    }

    fn stop(&mut self, epoch: u64) -> Result<(), Lost> {
        if !self.pair.as_ref().is_some_and(|pair| pair.open) || epoch <= self.epoch {
            return self.drop_pair();
        }
        self.neutral()?;
        self.epoch = epoch;
        self.deaf = false;
        if self.send(Channel::Stop, framed(&StopAnswer { epoch })) {
            Ok(())
        } else {
            self.drop_pair()
        }
    }

    /// Does what one message of the host asks.
    fn asked(&mut self, message: HostMessage, unknown: bool, now: Instant) -> Result<(), Lost> {
        use host_message::Message;
        eprintln!("[{}] {}", std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map(|t| t.as_millis()).unwrap_or(0), format_args!("ASKED {message:?}"));
        let open = self.pair.as_ref().is_some_and(|pair| pair.open);
        match message.message {
            Some(Message::Open(open_now)) if !open => self.open(&open_now),
            // The first message is Open, and there is one.
            Some(Message::Open(_)) => self.drop_pair(),
            _ if !open => self.drop_pair(),
            Some(Message::Perform(perform)) => self.perform(perform, unknown, now),
            Some(Message::Cancel(cancel)) => self.cancel(cancel.id),
            Some(Message::Watch(asked)) => self.device.watch(matches!(
                (self.kind, asked.watch),
                (Kind::Monitor, Some(watch::Watch::Monitor(_)))
                    | (Kind::Speaker, Some(watch::Watch::Speaker(_)))
                    | (Kind::Elements, Some(watch::Watch::Elements(_)))
            )),
            Some(Message::SendWhole(whole)) => {
                self.device.send_whole(whole.id);
                Ok(())
            }
            Some(Message::ReleaseSlot(slot)) => {
                self.device.release_slot(slot.slot);
                Ok(())
            }
            Some(Message::MicrophoneSound(sound)) => {
                let mut actions = self.running.iter_mut().chain(&mut self.queue);
                if let Some(action) = actions.find(|action| action.perform.id == sound.id) {
                    action.sound.extend(sound.sound);
                    action.resume = now;
                }
                Ok(())
            }
            // No device here has settings, and an unknown message is ignored.
            Some(Message::Configure(_) | Message::KeepAlive(_)) | None => Ok(()),
        }
    }

    fn open(&mut self, open: &Open) -> Result<(), Lost> {
        let description = match self.device.open(open)? {
            Ok(description) => description,
            Err(detail) => {
                eprintln!("the device does not open: {detail}");
                self.say(driver_message::Message::Fault(Fault { detail }))?;
                // Dropping the sender alone lets the fault go out before the connection ends.
                if let Some(pair) = self.pair.take() {
                    if let Some(stop) = &pair.stop {
                        stop.stream.end();
                    }
                    self.forget(pair.number)?;
                }
                return Ok(());
            }
        };
        self.epoch = open.epoch;
        self.deaf = false;
        if let Some(pair) = &mut self.pair {
            pair.open = true;
        }
        let silence = prost_types::Duration {
            seconds: MAX_SILENCE.as_secs() as i64,
            nanos: MAX_SILENCE.subsec_nanos() as i32,
        };
        self.say(driver_message::Message::Ready(Ready {
            max_silence: Some(silence),
            description: Some(description),
        }))
    }

    fn perform(&mut self, perform: Perform, unknown: bool, now: Instant) -> Result<(), Lost> {
        // What is not positive leaves no time to begin.
        let valid = perform
            .valid_for
            .and_then(|valid| Duration::try_from(valid).ok())
            .unwrap_or_default();
        let old = perform.epoch != self.epoch || self.deaf;
        let action = Running {
            perform,
            // An hour stands for any longer time.
            expires: now + valid.min(Duration::from_secs(3600)),
            at: 0,
            applied: None,
            sound: Vec::new(),
            resume: now,
        };
        if unknown {
            self.end(
                &action,
                Outcome::Failed,
                None,
                "a field is not known".into(),
            )
        } else if old {
            self.end(&action, Outcome::OldEpoch, None, String::new())
        } else {
            self.queue.push_back(action);
            Ok(())
        }
    }

    fn cancel(&mut self, id: u64) -> Result<(), Lost> {
        let mut running = self.running.take_if(|running| running.perform.id == id);
        if running.is_some() {
            self.settle(running.as_mut())?;
        }
        let waiting = self
            .queue
            .iter()
            .position(|waiting| waiting.perform.id == id)
            .and_then(|at| self.queue.remove(at));
        match running.or(waiting) {
            Some(mut action) => {
                let applied = action.applied.take();
                self.end(&action, Outcome::Cancelled, applied, String::new())
            }
            None => Ok(()),
        }
    }

    /// Does what the time asks for.
    fn tick(&mut self, now: Instant) -> Result<(), Lost> {
        let incomplete = |pair: &Pair| pair.actions.is_none() || pair.stop.is_none();
        if self
            .pair
            .as_ref()
            .is_some_and(|pair| incomplete(pair) && now >= pair.born + PARTNER)
        {
            return self.drop_pair();
        }
        if self.busy() && now >= self.heard + MAX_SILENCE {
            self.neutral()?;
            self.deaf = true;
            self.say(driver_message::Message::WentNeutral(WentNeutral {
                epoch: self.epoch,
            }))?;
        }
        Ok(())
    }

    /// Does one step of the action whose turn it is.
    fn act(&mut self, now: Instant) -> Result<(), Lost> {
        let mut action = match self.running.take() {
            Some(running) if running.resume > now => {
                self.running = Some(running);
                return Ok(());
            }
            Some(running) => running,
            None => match self.queue.pop_front() {
                Some(next) if next.expires < now => {
                    return self.end(&next, Outcome::Expired, None, String::new());
                }
                Some(next) => next,
                None => return Ok(()),
            },
        };
        for sound in action.sound.drain(..) {
            self.device.hear(sound);
        }
        let step = match &action.perform.action {
            Some(asked) => self.device.step(asked, &mut action.at)?,
            None => Step::Failed("the action is empty".into()),
        };
        match step {
            Step::More(applied, wait) => {
                let changed = action.applied.as_ref() != Some(&applied);
                let progress = ActionProgress {
                    id: action.perform.id,
                    applied: Some(Applied {
                        applied: Some(applied),
                    }),
                };
                action.applied = Some(applied);
                action.resume = now + wait;
                self.running = Some(action);
                if self.kind == Kind::Microphone && changed {
                    self.say(driver_message::Message::ActionProgress(progress))?;
                }
                Ok(())
            }
            Step::Done(applied) => {
                self.device.settle()?;
                if let Some(pair) = &mut self.pair {
                    if pair.after.len() == AFTER {
                        pair.after.pop_front();
                    }
                    pair.after.push_back(action.perform.id);
                }
                self.end(&action, Outcome::Done, Some(applied), String::new())
            }
            Step::Failed(why) => {
                self.settle(Some(&mut action))?;
                let applied = action.applied.take();
                self.end(&action, Outcome::Failed, applied, why)
            }
        }
    }

    fn observe(&mut self, now: Instant) -> Result<(), Lost> {
        if self.kind == Kind::Speaker && self.late() {
            // The next sound asks again.
            return Ok(());
        }
        let (observed, again) = self.device.observe(now)?;
        self.observe_at = again;
        let (Some(observed), Some(pair)) = (observed, &mut self.pair) else {
            return Ok(());
        };
        pair.sequence += 1;
        self.device.told(pair.sequence);
        let event = DriverEvent {
            sequence: pair.sequence,
            happened_ns: observed.happened_ns,
            after: std::mem::take(&mut pair.after).into(),
            answers: observed.answers,
            event: Some(observed.event),
        };
        self.say(driver_message::Message::Event(event))
    }
}
