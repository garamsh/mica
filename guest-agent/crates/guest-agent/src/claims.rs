//! The write-out, the freeze and the thaw of a Pod's claim volumes (ADR 0221): micad freezes them
//! before it pauses the VM, so the disks hold everything the guest was given while it is paused,
//! and a guest left frozen thaws itself.

use std::io;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use crate::exec::lock;
use crate::system::Pod;

/// How long after a freeze was asked the guest thaws by itself. micad takes no pause for one over a
/// frozen filesystem past half of it.
pub(crate) const THAW_AFTER: Duration = Duration::from_secs(10);

#[derive(Default)]
struct State {
    /// Counts the freezes and the thaws, so a freeze's own thaw leaves a later freeze alone.
    turn: u64,
    /// Why data was lost on its way to a claim. The kernel reports it once and drops the data, so
    /// every later write-out has to fail too.
    lost: Option<String>,
}

/// What the agent did last to its claim volumes. Its lock is held through a freeze and a thaw, so
/// a thaw never runs in the middle of a freeze and leaves it frozen after.
#[derive(Default)]
pub(crate) struct Claims {
    state: Mutex<State>,
}

impl Claims {
    pub(crate) fn sync(&self, pod: &dyn Pod) -> io::Result<()> {
        if let Some(why) = &lock(&self.state).lost {
            return Err(io::Error::other(why.clone()));
        }
        pod.sync_claims().inspect_err(|error| {
            lock(&self.state).lost = Some(format!("an earlier write-out failed: {error}"));
        })
    }

    /// Freeze the claims, and thaw them `after` this call began unless a thaw or another freeze
    /// came first.
    pub(crate) fn freeze(self: &Arc<Self>, pod: Arc<dyn Pod>, after: Duration) -> io::Result<()> {
        let asked = Instant::now();
        let mut state = lock(&self.state);
        state.turn += 1;
        let turn = state.turn;
        // A write that failed between the write-out and the freeze does not fail the freeze, so the
        // write-out is asked again: nothing is left to write, and it answers what was lost.
        let frozen = pod.freeze_claims().and_then(|()| {
            pod.sync_claims().inspect_err(|error| {
                state.lost = Some(format!("an earlier write-out failed: {error}"));
            })
        });
        let frozen = frozen.and_then(|()| {
            if asked.elapsed() < after {
                Ok(())
            } else {
                Err(io::Error::new(
                    io::ErrorKind::TimedOut,
                    "the freeze took longer than it may last",
                ))
            }
        });
        if let Err(error) = frozen {
            pod.thaw_claims()?;
            return Err(error);
        }
        drop(state);
        let claims = self.clone();
        std::thread::spawn(move || {
            std::thread::sleep(after.saturating_sub(asked.elapsed()));
            let state = lock(&claims.state);
            if state.turn == turn
                && let Err(error) = pod.thaw_claims()
            {
                eprintln!("guest-agent: thaw the claim volumes: {error}");
            }
        });
        Ok(())
    }

    pub(crate) fn thaw(&self, pod: &dyn Pod) -> io::Result<()> {
        let mut state = lock(&self.state);
        state.turn += 1;
        pod.thaw_claims()
    }
}

#[cfg(test)]
mod tests {
    use std::path::Path;
    use std::sync::atomic::{AtomicBool, Ordering};

    use super::*;
    use crate::containers::ContainerSpec;
    use crate::description::NetworkConfig;
    use crate::system::{Sandbox, VolumeSpec};

    #[derive(Default)]
    struct FakePod {
        frozen: AtomicBool,
        fails: AtomicBool,
        /// A write is lost when the claims are frozen, which the freeze does not say.
        loses: AtomicBool,
        slow: Duration,
    }

    impl FakePod {
        fn outcome(&self) -> io::Result<()> {
            if self.fails.load(Ordering::SeqCst) {
                return Err(io::Error::from(io::ErrorKind::StorageFull));
            }
            Ok(())
        }
    }

    impl Pod for FakePod {
        fn mount_root_disk(&self, _: &Path) -> io::Result<()> {
            Ok(())
        }
        fn switch_root(&self) -> io::Result<()> {
            Ok(())
        }
        fn prepare(&self, _: &[VolumeSpec], _: &NetworkConfig, _: bool) -> io::Result<()> {
            Ok(())
        }
        fn write_hosts(&self, _: &NetworkConfig) -> io::Result<()> {
            Ok(())
        }
        fn create(&self, _: &ContainerSpec, _: &Path) -> io::Result<Arc<dyn Sandbox>> {
            Err(io::Error::other("no containers here"))
        }
        fn sync_claims(&self) -> io::Result<()> {
            self.outcome()
        }
        fn freeze_claims(&self) -> io::Result<()> {
            std::thread::sleep(self.slow);
            self.frozen.store(true, Ordering::SeqCst);
            self.outcome()?;
            if self.loses.load(Ordering::SeqCst) {
                self.fails.store(true, Ordering::SeqCst);
            }
            Ok(())
        }
        fn thaw_claims(&self) -> io::Result<()> {
            self.frozen.store(false, Ordering::SeqCst);
            Ok(())
        }
    }

    const LONG: Duration = Duration::from_secs(60);

    fn frozen(pod: &FakePod) -> bool {
        pod.frozen.load(Ordering::SeqCst)
    }

    #[test]
    fn a_guest_left_frozen_thaws_itself() {
        let (claims, pod) = (Arc::new(Claims::default()), Arc::new(FakePod::default()));
        claims
            .freeze(pod.clone(), Duration::from_millis(200))
            .unwrap();
        assert!(frozen(&pod));
        let deadline = Instant::now() + Duration::from_secs(10);
        while frozen(&pod) {
            assert!(Instant::now() < deadline, "still frozen");
            std::thread::sleep(Duration::from_millis(5));
        }
    }

    #[test]
    fn a_freezes_own_thaw_leaves_a_later_freeze_alone() {
        let (claims, pod) = (Arc::new(Claims::default()), Arc::new(FakePod::default()));
        claims
            .freeze(pod.clone(), Duration::from_millis(50))
            .unwrap();
        claims.thaw(&*pod).unwrap();
        assert!(!frozen(&pod));
        claims.freeze(pod.clone(), LONG).unwrap();
        std::thread::sleep(Duration::from_millis(300));
        assert!(frozen(&pod));
    }

    #[test]
    fn a_freeze_that_fails_or_comes_too_late_leaves_nothing_frozen() {
        let claims = Arc::new(Claims::default());
        let failing = Arc::new(FakePod::default());
        failing.fails.store(true, Ordering::SeqCst);
        assert!(claims.freeze(failing.clone(), LONG).is_err());
        assert!(!frozen(&failing));

        let slow = Arc::new(FakePod {
            slow: Duration::from_millis(50),
            ..FakePod::default()
        });
        let late = claims.freeze(slow.clone(), Duration::from_millis(10));
        assert_eq!(
            late.map_err(|error| error.kind()),
            Err(io::ErrorKind::TimedOut)
        );
        assert!(!frozen(&slow));
    }

    #[test]
    fn a_write_lost_before_the_freeze_fails_it_and_every_later_write_out() {
        let (claims, pod) = (Arc::new(Claims::default()), Arc::new(FakePod::default()));
        claims.sync(&*pod).unwrap();
        pod.loses.store(true, Ordering::SeqCst);
        assert!(claims.freeze(pod.clone(), LONG).is_err());
        assert!(!frozen(&pod));
        pod.fails.store(false, Ordering::SeqCst);
        assert!(claims.sync(&*pod).is_err());
    }

    #[test]
    fn a_write_out_that_failed_fails_every_later_one() {
        let (claims, pod) = (Claims::default(), FakePod::default());
        claims.sync(&pod).unwrap();
        pod.fails.store(true, Ordering::SeqCst);
        assert!(claims.sync(&pod).is_err());
        pod.fails.store(false, Ordering::SeqCst);
        assert!(claims.sync(&pod).is_err(), "the lost data is not back");
    }
}
