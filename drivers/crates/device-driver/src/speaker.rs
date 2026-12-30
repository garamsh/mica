//! The speaker: what programs play into the sound server's sink, recorded from the sink's monitor.
//! Nothing is recorded, and the sink stands still, while nobody watches.

use std::ffi::CStr;
use std::mem;
use std::sync::mpsc::SyncSender;
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::Instant;

use crate::device::{Device, Lost, Observed, Step};
use crate::host::Input;
use crate::messages::driver::{Open, driver_event, perform, ready};
use crate::messages::speaker::{Description, Format, Sound};
use crate::sound::{RATE, SAMPLE, Server};

/// What the sink plays.
const MONITOR: &CStr = c"mica-speaker.monitor";
const CHANNELS: usize = 2;
/// The bytes of one sample of every channel.
const FRAME: usize = CHANNELS * SAMPLE;
/// How many samples of a channel one piece has as a rule: 5.3 ms, so 188 pieces a second.
const PIECE: u32 = 256;
/// The most that is kept of what was not told, one second; of more the oldest is left out.
const KEPT: usize = RATE as usize * FRAME;

/// What was recorded and not told.
#[derive(Default)]
struct Recorded {
    /// The place of the first sample kept, counted for one channel from the start of the watch.
    position: u64,
    samples: Vec<u8>,
}

impl Recorded {
    fn add(&mut self, samples: &[u8]) {
        self.samples.extend_from_slice(samples);
        let over = self
            .samples
            .len()
            .saturating_sub(KEPT)
            .next_multiple_of(FRAME);
        if over > 0 {
            self.samples.drain(..over);
            self.position += (over / FRAME) as u64;
        }
    }

    fn take(&mut self) -> Option<Sound> {
        let part = self.samples.split_off(self.samples.len() / FRAME * FRAME);
        let samples = mem::replace(&mut self.samples, part);
        if samples.is_empty() {
            return None;
        }
        let position = self.position;
        self.position += (samples.len() / FRAME) as u64;
        Some(Sound { position, samples })
    }
}

pub struct Speaker {
    server: Server,
    recorded: Arc<Mutex<Recorded>>,
    /// The stream of the watch.
    stream: Option<u32>,
}

fn locked(recorded: &Mutex<Recorded>) -> MutexGuard<'_, Recorded> {
    recorded.lock().unwrap_or_else(PoisonError::into_inner)
}

impl Speaker {
    pub fn new(inputs: SyncSender<Input>) -> Result<Self, Lost> {
        let recorded = Arc::new(Mutex::new(Recorded::default()));
        let record = recorded.clone();
        Ok(Self {
            server: Server::connect(inputs, move |samples| locked(&record).add(samples))?,
            recorded,
            stream: None,
        })
    }
}

impl Device for Speaker {
    fn open(&mut self, _: &Open) -> Result<Result<ready::Description, String>, Lost> {
        Ok(Ok(ready::Description::Speaker(Description {
            formats: vec![Format {
                rate: RATE,
                channels: CHANNELS as u32,
            }],
        })))
    }

    fn step(&mut self, _: &perform::Action, _: &mut usize) -> Result<Step, Lost> {
        Ok(Step::Failed("the speaker takes no action".into()))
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
        if let Some(before) = self.stream.take() {
            self.server.end_record(before)?;
        }
        *locked(&self.recorded) = Recorded::default();
        if on {
            self.stream = Some(self.server.start_record(MONITOR, PIECE)?);
        }
        Ok(())
    }

    fn observe(&mut self, _: Instant) -> Result<(Option<Observed>, Option<Instant>), Lost> {
        let sound = locked(&self.recorded).take();
        let observed = sound.map(|sound| Observed {
            event: driver_event::Event::Sound(sound),
            answers: 0,
        });
        Ok((observed, None))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn frames(from: u32, count: u32) -> Vec<u8> {
        (from..from + count).flat_map(u32::to_le_bytes).collect()
    }

    #[test]
    fn what_is_told_goes_on_where_the_piece_before_ended() {
        let mut recorded = Recorded::default();
        recorded.add(&frames(0, 3));
        recorded.add(&frames(3, 2));
        let sound = recorded.take().unwrap();
        assert_eq!((sound.position, sound.samples), (0, frames(0, 5)));
        assert!(recorded.take().is_none());
        recorded.add(&frames(5, 1));
        let sound = recorded.take().unwrap();
        assert_eq!((sound.position, sound.samples), (5, frames(5, 1)));
    }

    #[test]
    fn a_sample_that_came_in_parts_is_told_whole() {
        let mut recorded = Recorded::default();
        let both = frames(7, 2);
        recorded.add(&both[..6]);
        assert_eq!(recorded.take().unwrap().samples, both[..4]);
        recorded.add(&both[6..]);
        let sound = recorded.take().unwrap();
        assert_eq!((sound.position, sound.samples.as_slice()), (1, &both[4..]));
    }

    #[test]
    fn the_oldest_is_left_out_of_more_than_is_kept_and_the_position_shows_it() {
        let mut recorded = Recorded::default();
        for at in 0..3 {
            recorded.add(&frames(at * 40_000, 40_000));
        }
        let sound = recorded.take().unwrap();
        assert_eq!(sound.position, 72_000);
        assert_eq!(sound.samples, frames(72_000, 48_000));
    }
}
