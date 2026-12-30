//! Memory another program maps too: the screen's, which the X server fills, and the slots, which the
//! host reads.

use std::fs::{File, OpenOptions};
use std::io;
use std::ops::Range;

use memmap2::{MmapOptions, MmapRaw};

use crate::messages::driver::SharedMemory;

/// A DAX device is mapped only in whole pages of this size. A file may be mapped beyond its end.
const DAX_PAGE: u64 = 2 << 20;

/// What the contract allows a monitor.
const SLOTS: std::ops::RangeInclusive<u32> = 2..=16;
const SLOT_BYTES: std::ops::RangeInclusive<u64> = 4096..=(256 << 20);

pub struct Memory {
    map: MmapRaw,
}

impl Memory {
    pub fn map(file: &File, length: usize) -> io::Result<Self> {
        let map = MmapOptions::new().len(length).map_raw(file)?;
        Ok(Self { map })
    }

    /// Copies a part of `from` to `at`.
    #[expect(
        unsafe_code,
        reason = "no safe wrapper copies between memory other programs map"
    )]
    fn copy(&self, at: usize, from: &Self, part: Range<usize>) {
        assert!(part.start <= part.end && part.end <= from.map.len());
        assert!(at <= self.map.len() && part.len() <= self.map.len() - at);
        // SAFETY: both parts are inside their maps, as asserted, and two maps do not overlap. Another
        // program may write to them meanwhile, so they are never borrowed as a slice.
        unsafe {
            std::ptr::copy_nonoverlapping(
                from.map.as_ptr().add(part.start),
                self.map.as_mut_ptr().add(at),
                part.len(),
            );
        }
    }
}

/// The host's memory for frames.
pub struct Slots {
    memory: Memory,
    pub pool: u64,
    pub slot_bytes: usize,
    slots: Vec<Slot>,
}

struct Slot {
    held: bool,
    /// The rows that changed since the slot was written.
    stale: Range<usize>,
}

/// The rows that hold both.
fn both(a: &Range<usize>, b: &Range<usize>) -> Range<usize> {
    if a.is_empty() {
        return b.clone();
    }
    if b.is_empty() {
        return a.clone();
    }
    a.start.min(b.start)..a.end.max(b.end)
}

impl Slots {
    /// Maps what the host named, or says why it cannot.
    pub fn open(memory: &SharedMemory) -> Result<Self, String> {
        if !SLOTS.contains(&memory.slots) || !SLOT_BYTES.contains(&memory.slot_bytes) {
            return Err(format!(
                "{} slots of {} bytes are outside the contract",
                memory.slots, memory.slot_bytes
            ));
        }
        let length = (u64::from(memory.slots) * memory.slot_bytes).next_multiple_of(DAX_PAGE);
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&memory.path)
            .and_then(|file| Memory::map(&file, length as usize))
            .map_err(|e| format!("map {}: {e}", memory.path))?;
        Ok(Self {
            memory: file,
            pool: memory.pool,
            slot_bytes: memory.slot_bytes as usize,
            slots: (0..memory.slots)
                .map(|_| Slot {
                    held: false,
                    stale: 0..0,
                })
                .collect(),
        })
    }

    /// The first slot the host does not hold.
    pub fn free(&self) -> Option<usize> {
        self.slots.iter().position(|slot| !slot.held)
    }

    pub fn release(&mut self, slot: u32) {
        if let Some(slot) = self.slots.get_mut(slot as usize) {
            slot.held = false;
        }
    }

    /// Notes that rows of the picture changed.
    pub fn changed(&mut self, rows: &Range<usize>) {
        for slot in &mut self.slots {
            slot.stale = both(&slot.stale, rows);
        }
    }

    /// Brings a slot up to the picture, `height` rows of `stride` bytes, and gives it to the host.
    pub fn write(&mut self, slot: usize, picture: &Memory, stride: usize, height: usize) {
        let rows = std::mem::replace(&mut self.slots[slot].stale, 0..0);
        // The rows may be of a higher picture before this one.
        let part = rows.start.min(height) * stride..rows.end.min(height) * stride;
        self.memory
            .copy(slot * self.slot_bytes + part.start, picture, part);
        self.slots[slot].held = true;
    }
}

#[cfg(test)]
mod tests {
    use std::io::Read;

    use super::*;

    fn file(name: &str, content: &[u8]) -> io::Result<File> {
        let path = std::env::temp_dir().join(format!("{name}-{}", std::process::id()));
        std::fs::write(&path, content)?;
        let file = OpenOptions::new().read(true).write(true).open(&path);
        std::fs::remove_file(path)?;
        file
    }

    #[test]
    fn a_slot_gets_every_row_that_changed_since_it_was_written() -> io::Result<()> {
        const STRIDE: usize = 1024;
        let first = vec![1; 4 * STRIDE];
        let picture_file = file("mica-picture", &first)?;
        let picture = Memory::map(&picture_file, first.len())?;
        let slots_file = file("mica-slots", &[0; 2 * 4096])?;
        let mut slots = Slots {
            memory: Memory::map(&slots_file, 2 * 4096)?,
            pool: 1,
            slot_bytes: 4096,
            slots: vec![
                Slot {
                    held: false,
                    stale: 0..0,
                },
                Slot {
                    held: false,
                    stale: 0..0,
                },
            ],
        };
        slots.changed(&(0..4));
        slots.write(0, &picture, STRIDE, 4);
        assert_eq!(slots.free(), Some(1));

        let mut second = first.clone();
        second[STRIDE..2 * STRIDE].fill(2);
        std::os::unix::fs::FileExt::write_all_at(&picture_file, &second, 0)?;
        slots.changed(&(1..2));
        slots.write(1, &picture, STRIDE, 4);
        assert_eq!(slots.free(), None);
        slots.release(0);
        slots.release(9);
        assert_eq!(slots.free(), Some(0));
        slots.write(0, &picture, STRIDE, 4);

        let mut got = Vec::new();
        (&slots_file).read_to_end(&mut got)?;
        assert!(got[..4096] == second, "the first slot has the changed row");
        assert!(got[4096..] == second, "the second slot has all rows");
        Ok(())
    }
}
