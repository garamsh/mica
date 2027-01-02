//! The pointer: what an action does to the pointer of the screen, whichever server the screen has.

use std::time::{Duration, Instant};

use crate::device::{Device, Lost, Observed, Step};
use crate::messages::driver::{Open, applied, driver_event, perform, ready};
use crate::messages::pointer::{Applied, Description, Position, State, action::Action};

/// The buttons by their evdev codes: left, right, middle, side and extra.
pub const BUTTONS: [u32; 5] = [272, 273, 274, 275, 276];
/// A notch of a wheel, in the units of a Scroll.
const NOTCH: i64 = 120;
const MOST_CLICKS: u32 = 3;

/// The ways a wheel turns.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Way {
    Up,
    Down,
    Left,
    Right,
}

/// The pointer of a screen, as its server moves it. What was asked is done in its order.
pub trait Cursor {
    /// The size of the screen.
    fn size(&mut self) -> Result<(u32, u32), Lost>;
    /// Where the pointer is, once everything asked before is done.
    fn position(&mut self) -> Result<Position, Lost>;
    /// Moves the pointer to a pixel of the screen.
    fn go(&mut self, to: &Position) -> Result<(), Lost>;
    /// Presses or releases one of `BUTTONS`.
    fn button(&mut self, code: u32, down: bool) -> Result<(), Lost>;
    /// Turns a wheel by one notch.
    fn turn(&mut self, way: Way) -> Result<(), Lost>;
    /// Returns once everything asked before is done.
    fn sync(&mut self) -> Result<(), Lost>;
}

pub struct Pointer<C> {
    cursor: C,
    held: Vec<u32>,
    /// What was turned and is less than a notch, to the right and up.
    turned: (i64, i64),
    /// The notches of the running Scroll that are left.
    turning: (i64, i64),
    changed: bool,
}

fn known(code: u32) -> Result<(), String> {
    if BUTTONS.contains(&code) {
        Ok(())
    } else {
        Err(format!("the pointer has no button {code}"))
    }
}

/// Splits what was turned into notches and what is left.
fn notches(turned: &mut i64, by: i32) -> i64 {
    let all = *turned + i64::from(by);
    *turned = all % NOTCH;
    all / NOTCH
}

impl<C: Cursor> Pointer<C> {
    /// The device of a pointer nothing is held in.
    pub fn new(cursor: C) -> Self {
        Self {
            cursor,
            held: Vec::new(),
            turned: (0, 0),
            turning: (0, 0),
            changed: false,
        }
    }

    /// Moves the pointer, or says why it cannot.
    fn go(&mut self, to: Option<&Position>) -> Result<Result<(), String>, Lost> {
        let Some(to) = to else {
            return Ok(Err("a position is required".into()));
        };
        let (width, height) = self.cursor.size()?;
        if to.x < width && to.y < height {
            self.cursor.go(to)?;
            Ok(Ok(()))
        } else {
            Ok(Err(format!(
                "{}, {} is outside the {width}x{height} screen",
                to.x, to.y
            )))
        }
    }

    /// Does one step, and answers whether the action is done, or why it cannot be.
    fn act(&mut self, action: &Action, at: &mut usize) -> Result<Result<bool, String>, Lost> {
        // Everything is checked before anything is done.
        let can = match action {
            Action::Press(press) => known(press.button),
            Action::Release(release) => known(release.button),
            Action::Click(click) if self.held.contains(&click.button) => {
                Err("the button is held down".into())
            }
            Action::Click(click) if click.count > MOST_CLICKS => {
                Err(format!("at most {MOST_CLICKS} clicks are done at once"))
            }
            Action::Click(click) => known(click.button),
            Action::Move(_) | Action::Scroll(_) => Ok(()),
        };
        if let Err(why) = can {
            return Ok(Err(why));
        }
        let to = match action {
            Action::Move(to) => Some(to.to.as_ref()),
            Action::Click(click) => Some(click.at.as_ref()),
            Action::Scroll(scroll) => Some(scroll.at.as_ref()),
            Action::Press(_) | Action::Release(_) => None,
        };
        if let Some(to) = to
            && *at == 0
            && let Err(why) = self.go(to)?
        {
            return Ok(Err(why));
        }
        match action {
            Action::Move(_) => Ok(Ok(true)),
            Action::Press(a) => {
                if !self.held.contains(&a.button) {
                    self.held.push(a.button);
                    self.cursor.button(a.button, true)?;
                }
                Ok(Ok(true))
            }
            Action::Release(a) => {
                if self.held.contains(&a.button) {
                    self.held.retain(|held| *held != a.button);
                    self.cursor.button(a.button, false)?;
                }
                Ok(Ok(true))
            }
            Action::Click(click) => {
                self.cursor.button(click.button, true)?;
                self.cursor.button(click.button, false)?;
                *at += 1;
                Ok(Ok(*at >= click.count.max(1) as usize))
            }
            Action::Scroll(scroll) => {
                if *at == 0 {
                    self.turning = (
                        notches(&mut self.turned.0, scroll.horizontal),
                        notches(&mut self.turned.1, scroll.vertical),
                    );
                    *at = 1;
                }
                let (left, wheel) = if self.turning.0 != 0 {
                    (&mut self.turning.0, (Way::Right, Way::Left))
                } else {
                    (&mut self.turning.1, (Way::Up, Way::Down))
                };
                if *left != 0 {
                    let way = if *left > 0 { wheel.0 } else { wheel.1 };
                    *left -= left.signum();
                    self.cursor.turn(way)?;
                }
                Ok(Ok(self.turning == (0, 0)))
            }
        }
    }
}

impl<C: Cursor> Device for Pointer<C> {
    fn open(&mut self, _: &Open) -> Result<Result<ready::Description, String>, Lost> {
        self.changed = false;
        Ok(Ok(ready::Description::Pointer(Description {
            buttons: BUTTONS.to_vec(),
            checks_unchanged: false,
        })))
    }

    fn step(&mut self, action: &perform::Action, at: &mut usize) -> Result<Step, Lost> {
        let perform::Action::Pointer(action) = action else {
            return Ok(Step::Failed("the pointer does not take the action".into()));
        };
        let Some(action) = &action.action else {
            return Ok(Step::Failed("the action is empty".into()));
        };
        let done = match self.act(action, at)? {
            Ok(done) => done,
            Err(why) => return Ok(Step::Failed(why)),
        };
        self.changed = true;
        // The answer comes after everything asked before it.
        let applied = applied::Applied::Pointer(Applied {
            position: Some(self.cursor.position()?),
        });
        Ok(if done {
            Step::Done(applied)
        } else {
            Step::More(applied, Duration::ZERO)
        })
    }

    fn settle(&mut self) -> Result<(), Lost> {
        self.turning = (0, 0);
        Ok(())
    }

    fn neutral(&mut self) -> Result<(), Lost> {
        for code in std::mem::take(&mut self.held) {
            self.cursor.button(code, false)?;
        }
        self.turned = (0, 0);
        self.cursor.sync()
    }

    fn holds(&self) -> bool {
        !self.held.is_empty()
    }

    fn observe(&mut self, _: Instant) -> Result<(Option<Observed>, Option<Instant>), Lost> {
        if !std::mem::take(&mut self.changed) {
            return Ok((None, None));
        }
        let state = State {
            position: Some(self.cursor.position()?),
            held: self.held.clone(),
        };
        let event = driver_event::Event::Pointer(state);
        Ok((Some(Observed::now(event)), None))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parts_of_a_notch_add_up_and_the_way_back_undoes_them() {
        let mut turned = 0;
        assert_eq!(notches(&mut turned, 60), 0);
        assert_eq!(notches(&mut turned, 60), 1);
        assert_eq!(notches(&mut turned, -300), -2);
        assert_eq!(notches(&mut turned, 60), 0);
        assert_eq!(turned, 0);
    }
}
