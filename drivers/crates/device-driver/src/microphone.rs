//! The microphone: the sound its host sends, played into a sink of the sound server that programs
//! record from. While nobody speaks nothing plays there, and programs record silence.

use std::ffi::CStr;
use std::mem;
use std::sync::mpsc::SyncSender;
use std::time::{Duration, Instant};

use crate::device::{Device, Lost, Observed, Step};
use crate::host::Input;
use crate::messages::driver::{Open, applied, perform, ready};
use crate::messages::microphone::{Applied, Description, Format, Sound, action};
use crate::sound::{RATE, SAMPLE, Server};

/// What programs record from.
const SINK: &CStr = c"mica-microphone";
const FORMAT: Format = Format {
    rate: RATE,
    channels: 1,
};
/// The most samples that wait to be played.
const MAX_AHEAD: u64 = RATE as u64;
/// How often the host is told how far a Speak got. The last samples, too, reach the programs in this
/// time once the server took them.
const PROGRESS: Duration = Duration::from_millis(20);

/// A Speak that goes on.
#[derive(Default)]
struct Speak {
    /// How many samples came.
    given: u64,
    last: bool,
    /// All that came was played.
    over: bool,
}

pub struct Microphone {
    server: Server,
    /// What came since the last step.
    came: Vec<Sound>,
    speak: Option<Speak>,
    /// How many samples programs were given of the last Speak.
    heard: u64,
}

impl Microphone {
    pub fn new(inputs: SyncSender<Input>) -> Result<Self, Lost> {
        Ok(Self {
            server: Server::connect(inputs, |_| {})?,
            came: Vec::new(),
            speak: None,
            heard: 0,
        })
    }
}

impl Speak {
    /// Adds a piece after those before it, or says why it cannot be.
    fn add(&mut self, piece: &Sound, heard: u64) -> Result<(), String> {
        let samples = (piece.samples.len() / SAMPLE) as u64;
        if self.last {
            return Err("sound came after the last piece".into());
        }
        if piece.position != self.given {
            return Err(format!(
                "a piece begins at {} and the one before it ended at {}",
                piece.position, self.given
            ));
        }
        if !piece.samples.len().is_multiple_of(SAMPLE) {
            return Err("a piece ends inside a sample".into());
        }
        if self.given + samples > heard + MAX_AHEAD {
            return Err(format!("sound is more than {MAX_AHEAD} samples ahead"));
        }
        self.given += samples;
        self.last = piece.last;
        Ok(())
    }
}

impl Device for Microphone {
    fn open(&mut self, _: &Open) -> Result<Result<ready::Description, String>, Lost> {
        Ok(Ok(ready::Description::Microphone(Description {
            formats: vec![FORMAT],
            max_ahead: MAX_AHEAD,
        })))
    }

    fn step(&mut self, asked: &perform::Action, _: &mut usize) -> Result<Step, Lost> {
        let perform::Action::Microphone(asked) = asked else {
            return Ok(Step::Failed("it is no action of a microphone".into()));
        };
        let Some(action::Action::Speak(asked)) = &asked.action else {
            return Ok(Step::Failed("the action is empty".into()));
        };
        if asked.format != Some(FORMAT) {
            return Ok(Step::Failed(
                "the format is not one of the microphone's".into(),
            ));
        }
        if self.speak.is_none() {
            self.server.start_play(SINK)?;
            self.heard = 0;
        }
        let speak = self.speak.get_or_insert_default();
        for piece in mem::take(&mut self.came) {
            if let Err(why) = speak.add(&piece, self.heard) {
                return Ok(Step::Failed(why));
            }
            self.server.play(&piece.samples)?;
            if piece.last {
                self.server.play_out()?;
            }
        }
        self.heard = self.server.played().clamp(self.heard, speak.given);
        let applied = applied::Applied::Microphone(Applied { heard: self.heard });
        if speak.over {
            return Ok(Step::Done(applied));
        }
        speak.over = speak.last && self.heard == speak.given;
        Ok(Step::More(applied, PROGRESS))
    }

    fn hear(&mut self, sound: Sound) {
        self.came.push(sound);
    }

    /// Ends the sound of a Speak that is over, in whatever way.
    fn settle(&mut self) -> Result<(), Lost> {
        self.came.clear();
        if let Some(speak) = self.speak.take() {
            self.heard = self.server.end_play()?.clamp(self.heard, speak.given);
        }
        Ok(())
    }

    fn neutral(&mut self) -> Result<(), Lost> {
        self.settle()
    }

    fn holds(&self) -> bool {
        false
    }

    fn observe(&mut self, _: Instant) -> Result<(Option<Observed>, Option<Instant>), Lost> {
        Ok((None, None))
    }

    fn applied(&self) -> Option<applied::Applied> {
        Some(applied::Applied::Microphone(Applied { heard: self.heard }))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn piece(position: u64, samples: usize, last: bool) -> Sound {
        Sound {
            position,
            samples: vec![1; samples * SAMPLE],
            last,
        }
    }

    #[test]
    fn a_piece_is_taken_where_the_one_before_it_ended_and_no_further_ahead_than_is_offered() {
        let mut speak = Speak::default();
        assert_eq!(speak.add(&piece(0, 100, false), 0), Ok(()));
        assert!(speak.add(&piece(99, 1, false), 0).is_err(), "twice");
        assert!(speak.add(&piece(101, 1, false), 0).is_err(), "a gap");
        assert!(speak.add(&piece(100, RATE as usize, false), 99).is_err());
        assert_eq!(speak.add(&piece(100, RATE as usize, false), 100), Ok(()));
        assert_eq!(speak.add(&piece(48_100, 0, true), 100), Ok(()));
        assert!(speak.add(&piece(48_100, 0, true), 100).is_err(), "it ended");
    }

    #[test]
    fn half_a_sample_is_refused() {
        let half = Sound {
            position: 0,
            samples: vec![1; 3],
            last: false,
        };
        assert!(Speak::default().add(&half, 0).is_err());
    }
}
