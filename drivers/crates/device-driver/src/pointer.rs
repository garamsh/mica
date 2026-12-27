//! The pointer, by XTest.

use std::time::{Duration, Instant};

use x11rb::protocol::Event as ScreenEvent;
use x11rb::protocol::xproto::ConnectionExt as _;

use crate::device::{Device, Kind, Observed, Step};
use crate::messages::driver::{Open, applied, driver_event, perform, ready};
use crate::messages::pointer::{Applied, Description, Position, State, action::Action};
use crate::screen::{Lost, Screen};

/// The buttons by their evdev codes, left, right, middle, side and extra, and what X calls them.
const BUTTONS: [(u32, u8); 5] = [(272, 1), (273, 3), (274, 2), (275, 8), (276, 9)];
/// X's wheel has a button for each way it turns.
const UP: u8 = 4;
const DOWN: u8 = 5;
const LEFT: u8 = 6;
const RIGHT: u8 = 7;
/// A notch of a wheel, in the units of a Scroll.
const NOTCH: i64 = 120;
const MOST_CLICKS: u32 = 3;

pub struct Pointer {
    screen: Screen,
    held: Vec<u32>,
    /// What was turned and is less than a notch, to the right and up.
    turned: (i64, i64),
    /// The notches of the running Scroll that are left.
    turning: (i64, i64),
    changed: bool,
}

fn button(code: u32) -> Result<u8, String> {
    BUTTONS
        .iter()
        .find(|(known, _)| *known == code)
        .map(|(_, button)| *button)
        .ok_or_else(|| format!("the pointer has no button {code}"))
}

/// Splits what was turned into notches and what is left.
fn notches(turned: &mut i64, by: i32) -> i64 {
    let all = *turned + i64::from(by);
    *turned = all % NOTCH;
    all / NOTCH
}

impl Pointer {
    pub fn new(screen: Screen) -> Result<Self, Lost> {
        screen.needs(x11rb::protocol::xtest::X11_EXTENSION_NAME)?;
        // A driver before this one may have died with a button down.
        screen.let_go(Kind::Pointer)?;
        Ok(Self {
            screen,
            held: Vec::new(),
            turned: (0, 0),
            turning: (0, 0),
            changed: false,
        })
    }

    fn position(&self) -> Result<Position, Lost> {
        let at = self.screen.conn.query_pointer(self.screen.root)?.reply()?;
        Ok(Position {
            x: u32::try_from(at.root_x).unwrap_or(0),
            y: u32::try_from(at.root_y).unwrap_or(0),
        })
    }

    /// Moves the pointer, or says why it cannot.
    fn go(&self, to: Option<&Position>) -> Result<Result<(), String>, Lost> {
        let Some(to) = to else {
            return Ok(Err("a position is required".into()));
        };
        let (width, height) = self.screen.size()?;
        match (i16::try_from(to.x), i16::try_from(to.y)) {
            (Ok(x), Ok(y)) if to.x < width && to.y < height => {
                self.screen.move_to(x, y)?;
                Ok(Ok(()))
            }
            _ => Ok(Err(format!(
                "{}, {} is outside the {width}x{height} screen",
                to.x, to.y
            ))),
        }
    }

    /// Does one step, and answers whether the action is done, or why it cannot be.
    fn act(&mut self, action: &Action, at: &mut usize) -> Result<Result<bool, String>, Lost> {
        // Everything is checked before anything is done.
        let press = match action {
            Action::Press(press) => button(press.button),
            Action::Release(release) => button(release.button),
            Action::Click(click) if self.held.contains(&click.button) => {
                Err("the button is held down".into())
            }
            Action::Click(click) if click.count > MOST_CLICKS => {
                Err(format!("at most {MOST_CLICKS} clicks are done at once"))
            }
            Action::Click(click) => button(click.button),
            Action::Move(_) | Action::Scroll(_) => Ok(0),
        };
        let press = match press {
            Ok(button) => button,
            Err(why) => return Ok(Err(why)),
        };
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
                    self.screen.button(press, true)?;
                }
                Ok(Ok(true))
            }
            Action::Release(a) => {
                if self.held.contains(&a.button) {
                    self.held.retain(|held| *held != a.button);
                    self.screen.button(press, false)?;
                }
                Ok(Ok(true))
            }
            Action::Click(click) => {
                self.screen.button(press, true)?;
                self.screen.button(press, false)?;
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
                    (&mut self.turning.0, (RIGHT, LEFT))
                } else {
                    (&mut self.turning.1, (UP, DOWN))
                };
                if *left != 0 {
                    let wheel = if *left > 0 { wheel.0 } else { wheel.1 };
                    *left -= left.signum();
                    self.screen.button(wheel, true)?;
                    self.screen.button(wheel, false)?;
                }
                Ok(Ok(self.turning == (0, 0)))
            }
        }
    }
}

impl Device for Pointer {
    fn open(&mut self, _: &Open) -> Result<Result<ready::Description, String>, Lost> {
        self.changed = false;
        Ok(Ok(ready::Description::Pointer(Description {
            buttons: BUTTONS.iter().map(|(code, _)| *code).collect(),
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
            position: Some(self.position()?),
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
            if let Ok(button) = button(code) {
                self.screen.button(button, false)?;
            }
        }
        self.turned = (0, 0);
        self.screen.sync()
    }

    fn holds(&self) -> bool {
        !self.held.is_empty()
    }

    fn observe(&mut self, _: Instant) -> Result<(Option<Observed>, Option<Instant>), Lost> {
        if !std::mem::take(&mut self.changed) {
            return Ok((None, None));
        }
        let state = State {
            position: Some(self.position()?),
            held: self.held.clone(),
        };
        let event = driver_event::Event::Pointer(state);
        Ok((Some(Observed { event, answers: 0 }), None))
    }

    fn event(&mut self, _: &ScreenEvent, _: Instant) -> Result<(), Lost> {
        Ok(())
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
