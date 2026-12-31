# ADR 0258: A tree that misses a program says that it is cut, and the program is asked again after a wait that doubles, amending ADR 0257 items 4 and 5

> Status: accepted
> Date: 2027-01-01

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0257](./0257-the-elements-of-a-screen-are-what-it-shows-read-over-at-spi-from-every-program-the-browser-too-and-a-tree-is-an-observation-for-the-pointer-as-well-as-for-its-nodes.md) item 5 leaves a program that does not answer within 500 milliseconds out of a tree, and `cut` does not say so. A client takes the tree for the screen, and acts as though the program were not on it.
- Item 4 reads again when a program or the screen says that something changed. A program that was busy and says nothing more stays out of the tree.

## Decision

1. **`cut` says that the tree is not all that the screen shows**, so also that a program which did not answer is missing. A client does the same with it whatever the reason.
2. **A program that did not answer is asked again after 1 second, without waiting for a change.** Each time it does not answer again the wait doubles, up to 60 seconds. One that answers starts over.
3. **The wait is each program's own, and it is not asked before the wait is over**, so that other programs are read no later for it. The time waited for it does not count in the rest of item 4. An event of its own says that it may be alive: it is then asked 1 second after it was last asked, and no sooner however often it tells, and its wait keeps doubling.
4. **Nothing is asked while nobody watches**, and a tree that is read again and is the same as the one before is not sent.

## What this amends

- ADR 0257 item 4: one more reason to read again, and what the rest is counted from.
- ADR 0257 item 5: what `cut` says.

## Consequences

- A program that recovers is read within a second once it tells of itself, and within its wait, 60 seconds at most, when it says nothing.
- A program that never answers holds up one reading by 500 milliseconds each time its wait ends, and one that goes on telling of itself, once a second.
- A tree stays `cut` for as long as a program that does not answer is on the bus.

## Alternatives rejected

- **A field of its own for a missing program.** A client has the same to do, and a field can be added later without breaking one.
- **Asking every program in every reading.** One that does not answer adds its 500 milliseconds to each, and others are read later for it.
