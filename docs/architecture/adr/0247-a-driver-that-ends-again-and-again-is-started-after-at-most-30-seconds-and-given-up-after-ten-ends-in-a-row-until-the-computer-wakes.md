# ADR 0247: A driver that ends again and again is started after at most 30 seconds, and given up after ten ends in a row until the computer wakes

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- A driver runs in a guest that may be hostile, or simply broken, and the process that reads a computer's guest may be ended by it ([ADR 0236](./0236-the-reader-of-a-guests-messages-is-not-trusted-and-ends-with-mica-node-and-micad-hands-it-descriptors-on-a-socket-of-their-own-for-a-ticket-amending-adr-0233-item-8.md)). Neither says when either is started again.
- Each end and start of a device makes every observation of the computer stale, those of its other devices too. A driver that ends every second would keep a client from ever acting on what it saw.
- Each start costs the node a connection for each device, new shared memory for a monitor, and for the process a program's start.

## Decision

1. **The wait doubles with each end in a row**, from 250 milliseconds to at most 30 seconds.
2. **After the tenth end in a row nothing is started any more** until the computer wakes from sleep or its devices are made anew, as after a restart of `mica-node`. That is after about a minute and a half of waiting. A start that failed is an end too.
3. **One that was up for a minute counts as sound**, and its end as the first in a row.
4. **A device is counted apart, and the process apart from the devices.** A device that was given up leaves the others up. When the process is given up, all the computer's devices are down.
5. **A driver that broke the contract counts as one that ended**, and no worse: a defect and an attack look alike from the host.

## Consequences

- A driver that cannot work makes a computer's observations stale at most ten times, and then no more.
- A guest whose driver is repaired while the computer runs, after it was given up, has the device again only after a sleep and a wake. Until then it is listed among the capabilities, and whatever is asked of it is answered as of a device that is down.
- A guest can keep a driver that is up for a minute each time ending for ever. It harms its own computer alone.

## Signs the decision was wrong

- Devices are found given up in computers whose drivers work, as where a guest under load takes longer than all the waits to have them ready.
- Users put a computer to sleep to get a device back.

## Options considered

- **Never give up, at the longest wait.** Every 30 seconds the computer's observations would go stale and new shared memory be made, for a driver that never worked.
- **Give up at the first break of the contract.** A driver with a rare defect would then be lost until the next sleep, and a hostile guest gains nothing from being tried again.
- **Leave it to the guest's init to start the driver again.** It does start the program; only the host can open the device.
