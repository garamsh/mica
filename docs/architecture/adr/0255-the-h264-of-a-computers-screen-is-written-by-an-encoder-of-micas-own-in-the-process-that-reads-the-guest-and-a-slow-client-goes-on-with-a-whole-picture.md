# ADR 0255: The H.264 of a computer's screen is written by an encoder of MICA's own, in the process that reads the guest, and a slow client goes on with a whole picture

> Status: accepted
> Date: 2026-12-30

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0232](./0232-the-computer-contracts-v1alpha1-is-messages-over-an-upgraded-http-connection-the-first-holder-of-a-role-keeps-a-device-and-the-role-is-asked-for-as-a-resource-of-its-own-amending-adr-0125-items-6-and-7.md) item 16 has the H.264 for a network made on the host, once for a computer's screen, in the process that reads the guest's messages. It does not say by what.
- That process is a static Go program ([ADR 0246](./0246-the-program-that-reads-a-computers-guest-is-a-process-of-mica-nodes-that-the-kernel-holds-in-an-empty-root-empty-namespaces-a-memory-limit-and-a-list-of-system-calls.md)). It is in an empty root, may start no program and may map no memory as code. What it encodes, a hostile guest drew.
- It knows which parts of a picture changed, since it compares each picture with the one before it.

## Decision

The rules are in [computer.md](../computer.md), CC-48, and [device-driver.md](../device-driver.md); this records what was chosen.

1. **MICA has an encoder of its own**, in Go, in `host/internal/devices/h264/`. It writes the constrained baseline profile, which every decoder reads, and no picture waits for a later one. It is made for a screen: what did not change is skipped, what was scrolled is found where it was, and the rest is written as pictures are, at one quality.
2. **The quality is fixed**, and a picture above 4 MiB is written coarser. The process writes at most 60 pictures and about 8 MiB a second, and leaves out the pictures that come faster.
3. **Every watch in H.264 gets the same pictures.** They wait for a client in order, about half a second of them. One that takes them more slowly loses those that wait and goes on with a whole one.
4. **ffmpeg's decoder is the judge in the tests**: each sample it decodes has to be the one the encoder predicts the next picture from. It ships in nothing.

## Consequences

- No program, library or licence joins the release for it.
- On four processors of the build machine of this change, a page of text of 1920x1080 took 35 ms and 685 kB as a whole picture, the same page scrolled 20 to 25 ms and 25 to 90 kB, and a change of 64 by 64 pixels 1 ms and 3 kB. x264, core 164, wrote the same whole picture in 773 kB with its preset `ultrafast` at the same quantizer.
- Moving video on the screen costs more than a general encoder would take: nothing finer than whole samples is searched, a macroblock is not divided, and there is no filter between blocks.
- The process needs memory for three more copies of the picture, which its limit counts.
- A defect of the encoder shows on a client's screen, and reaches no further than what a guest that broke into the process can do.

## Signs the decision was wrong

- Clients on real networks fall behind on screens with moving video, so that whole pictures are most of what they get.
- Decoders refuse the stream, or read it otherwise than ffmpeg does.

## Options considered

- **x264.** It writes smaller pictures of moving video. It is C under the GPL, and a program that is linked with it ships under the GPL too.
- **OpenH264, linked by cgo.** Its source is under a BSD licence. The program would no longer be built without a C++ compiler for each architecture, and would parse a guest's pixels in C++.
- **OpenH264 or another encoder in WebAssembly.** A compiler of it needs memory that becomes code, which the process may not map, and an interpreter is many times slower than what it runs.
- **An encoder as a second confined program.** Each computer would have two processes to start, to bound and to end, and the pictures would be copied once more.
- **The graphics hardware of the node.** Few nodes that run VMs have any, and the process would need its device files.
