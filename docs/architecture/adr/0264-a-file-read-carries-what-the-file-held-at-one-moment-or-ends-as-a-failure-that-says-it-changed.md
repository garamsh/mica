# ADR 0264: A file read carries what the file held at one moment, or ends as a failure that says it changed

> Status: accepted
> Date: 2027-01-02

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- A file read is a stream of chunks. Nothing looked whether the file changed between the first and the last, so a read that succeeded could carry the start of one content and the end of another. A client that has to know read the file again with a command.
- A read whose connection to the guest broke was opened again, and went on behind the bytes it had passed on. The second read could find another content.
- From Linux 6.13 ext4, tmpfs and an overlay of them have multigrain timestamps: a change after the times of a file were asked for never gets the times that were answered (the kernel's `filesystems/multigrain-ts`). The guest kernel is 6.18.63 (`image/pkgs/kernel/pin.env`). Before, a change within one tick of the clock could leave both times as they were.
- The times say that something changed, not what. The time of the last modification can be put back. The time of the last change moves with a mode, an owner, a name and another file taking the name too, and a file that is written to all the time, such as a log, moves both at each read.

## Decision

1. **The guest agent looks at the open file before the first byte and after the last**: its size and the times of its last modification and last change. When all are as they were, the content is.
2. **When one is not, the agent reads the file a second time and compares.** Bytes that were the same before and after the end was reached are what the file held at that moment, so the read is whole. Otherwise it fails. The first read is kept as a 64-bit sum, not as bytes.
3. **So a read is whole, whatever else changed, when its bytes stayed**: a mode, an owner or a name; another file that took the name, where the content is the opened file's; and bytes added behind the end. A log is read up to where its end was, however often it is written to.
4. **The agent holds one chunk back.** It answers the last chunk only once it knows that the read is whole. So a file of one chunk, 64 KiB, that changed is a failure with nothing before it.
5. **The failure is one of its own.** The guest agent ends the stream as `ABORTED` with a `FileChanged` detail, the runtime API as failed with `file_changed` in its `Failure` (release 28), and the node API answers the problem `file-changed`, 409, while its answer has not begun. A client may read again. Once the answer began it ends short, as after any other failure: over HTTP/2 its stream is reset, over HTTP/1.1 the connection closes before the end of the body. A client on HTTP/1.1 cannot tell that from a lost connection and does not have to: it reads again after either.
6. **A connection to the guest that breaks after a chunk was passed on ends the read.** It is opened again only while nothing was.
7. **The promise is the feature `whole-read/v1` of the Guest Agent.** A Machine whose agent is older ends a read cleanly whatever changed, and the Machine's `guest_agent` says which it has.

## What a read does not notice

- A write that was under way before the read began.
- A write through a memory mapping. The kernel moves a file's times when a page is first written, and not at each store after it.
- Bytes that changed and were back before the second reading, and a change while the guest's clock is set back to the very time the file had.
- A change under a filesystem that does not keep these times, such as a network filesystem a guest mounts itself.

A file that grows faster than its chunks are taken has no end, as before.

## Consequences

- A read of a file that nobody changes costs two looks and the sum, and no second reading.
- A read of a large file that changed costs a second reading before its last chunk.
- A read that broke off after its first chunk used to go on and now ends short. The client reads again, as it does for a connection of its own.
- `runtimeapitest`'s `WholeRead` needs four more programs in the image of its caller, which change a file in place.

## Alternatives rejected

- **A lease on the file (`F_SETLEASE`).** The kernel refuses a read lease on a file that anyone has open for writing, which a log always is, and a writer waits until the reader gives it up.
- **`inotify` on the file.** It tells of a write after it was made, so the last one can be missed, and it does not say what was written.
- **The inode's change counter.** The kernel keeps one and gives it to no program.
- **Failing on every look that differs.** A log could fail for ever, and a file that only had its mode changed would.
- **Ending a read at the size the file had before its first byte.** A file written anew and longer would be read up to the middle of its new content, which looks the same as one that grew.
- **Reading again within the agent until a read is whole.** What was sent cannot be taken back, and a client knows better how long to go on.
- **A digest at the end of the answer.** It says what was read, not that the file held it.
