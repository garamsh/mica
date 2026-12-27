# ADR 0237: A computer counts its limits by caller and keeps room for a session that names the role person at its upgrade, amending ADR 0232 item 13

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0232](./0232-the-computer-contracts-v1alpha1-is-messages-over-an-upgraded-http-connection-the-first-holder-of-a-role-keeps-a-device-and-the-role-is-asked-for-as-a-resource-of-its-own-amending-adr-0125-items-6-and-7.md) puts the halt of a computer inside a session, and the contract lets a computer bound its sessions. One agent that opens as many as the computer allows would keep a person from halting it.
- When a session is opened the computer does not know its role: item 13 gives it one role, which the first request that names one sets.

## Decision

The rules are in [computer.md](../computer.md), CC-42 and CC-46; this records what was chosen.

1. **Limits count by caller**, the subject and its actor together, so one caller cannot use up another's.
2. **Room for a person is kept beyond the limits**: for each caller, one more session and a pool for it. The newest session that needs the place takes it from the caller's older one, so a connection that was lost does not hold it.
3. **A session may name its role at the upgrade**, which the policy is asked for there. Only one that named `person` there gets the room that is kept. This adds to ADR 0232 item 13, which stands otherwise.

## Consequences

- An agent cannot keep a person from halting the computer, and neither can a script that runs under that person's own credential and does not name `person`. One that names it takes the room that is kept.
- A person's program names the role at the upgrade; one that does not still works until the limit is met.
- A computer that bounds all callers together allows at least twice what one may have.

## Signs the decision was wrong

- Scripts name the role `person` to get the room that is kept, and people are refused again.

## Options considered

- **Only a limit for each caller.** Many agents together, or a person's own script, would still fill the computer.
- **Room for every caller without an actor.** A script without one would fill it.
- **A halt as a base call, outside sessions.** It would be a second way to do one thing, and a person still could not see the screen.
- **A person's session ends the oldest of the agents'.** An agent would lose its work to a person who only looks.
