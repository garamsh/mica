# ADR 0107: A host records each Machine's finished connections on its journal and stops a Machine past its most tries in a window, which orch records with the reason egress-limit

> Status: retired by PR #1250: mica-hostd's connection records and orch were removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #1027, items 4 and 5 of the MICA Lead's decision in its body, which carries out sauce's decision 3 on garamsh/garam#2502. Items 1 to 3 are [ADR 0105](./0105-a-host-holds-each-machines-egress-to-no-mail-port-a-rate-and-a-number-of-open-connections-in-its-table-inet-naru-and-keeps-what-a-create-asked-for-as-a-micad-annotation.md), which this ADR adds to and does not change.

## Context

- **The decision to carry out** (#1027's body): one structured journal line per finished outbound connection (Machine, caller, destination address and port, start, duration, bytes each way), from conntrack, on the host's journal, with no payload; no cluster-wide collection in the first release. A Machine that keeps hitting the connection cap, or tries mail ports more than a set number of times in a window, is stopped by its host with a reason, and orch records it as a Machine event `machine.stopped` with the reason `egress-limit`, which the caller reads. The bandwidth cap shapes and does not stop.
- **What ADR 0105 left open.** Its rules count drops in one counter per rule, for all Machines together, so no count says which Machine tried. A connection through the egress gateway is, to conntrack, the Machine's connection to `--machine-gateway` port 3128; the gateway's own connection to the destination leaves from the host's address, with no mark of the Machine, and mica-egress already writes a record of each request and tunnel (`egress request`, `egress tunnel`: the Machine's address as `source`, its ID as `workspace`, the `host` and `port` it asked for, and a tunnel's bytes) on the same host's journal.
- **Who knows the caller.** A host knows a microVM by its name; the caller and the caller's name for a Machine are orch's, or single-host mode's.

## Decision

**hostd writes one journal line for each finished connection a Machine began, from conntrack's destroy events; counts each Machine's dropped mail-port packets and connections past its number in dynamic sets of `inet naru`; and stops a Machine whose tries in a window pass the host's most, keeping the stop for orch and single-host mode, which set the Machine's desired state to stopped with `stopReason` `egress-limit`.**

1. **The record.** hostd listens to conntrack's destroy events (`github.com/ti-mo/conntrack`) and turns on `nf_conntrack_acct` and `nf_conntrack_timestamp` at start, without which a destroyed flow carries no bytes and no times. For each flow whose first packet came from a Machine's address (a microVM on no network), it writes on its standard error, which systemd keeps in the journal, one JSON line `egress connection` with `microvm`, `caller`, `machine`, `protocol`, `destination`, `port` (absent for a protocol with none), `via` (`direct` or `gateway`), `start`, `durationMs`, `bytesSent` and `bytesReceived`. A flow carries no payload, so the line holds none. A connection the chain `machine_limits` dropped is never confirmed, so it is counted (item 2) and not recorded. A listener the kernel overran (ENOBUFS) is logged and listened to again after a second.
2. **A connection through the gateway.** Its line names the gateway's address and port 3128 as destination, with `via` `gateway`, and its bytes are the Machine's with the gateway. The destination it reached is mica-egress's own record on the same journal, which names the Machine by its address and ID; hostd does not attribute the gateway's own connections, which leave from the host's address.
3. **The count.** The rules `a Machine to a mail port` and `a Machine over its connections` also add the Machine's address to the dynamic sets `mail_tries` and `connection_tries`, whose elements carry a counter. hostd reads both sets (`nft -j list set`) every 15 seconds and keeps what each address counted since the last read for the length of the window, as the tries of the microVM that held the address at that read: an address a new microVM took starts its window empty. A count lower than the last, as after the table was replaced, counts from zero.
4. **The stop.** A Machine that, within `--egress-window` (default 10 minutes, 1 minute to 24 hours), sent more than `--egress-stop-mail-tries` packets to a mail port (default 50) or tried more than `--egress-stop-connection-tries` new connections past its number (default 1000) is stopped: hostd keeps the stop (`reason` `egress-limit`, a `detail` saying which and how many, `at`) in `--egress-stops-state`, then stops the microVM through micad with 10 seconds' grace, and logs `egress limit stop`. The host API's microVM reports it as `hostStop` while the microVM does not run; a start, a create or a delete of the microVM ends it. The counts are tries, packets dropped, not connections: a TCP client sends a refused SYN several times. All of it runs only with `--management-prefix`, as `inet naru` does.
5. **The owner.** The host API's create takes `owner` (`caller`, `machine`), refused with `network`, which hostd keeps as the micad annotation `mica-hostd/owner` and names in the record and the stop. Orch and single-host mode send it.
6. **Orch and single-host mode.** A Machine desired running whose microVM is stopped with a `hostStop`, under the generation it ran in, is not started again: its desired state is set to stopped in a new generation already observed, its phase to stopped, its reason to the host's detail, and its `stopReason` to the host's reason, in one status event of the caller's log; orch also appends `machine.stopped` to the fleet's log (`reason`, `detail`, `host`, `microvm`). The Machine runs again when its caller starts it, which clears `stopReason`. The Machine API's status takes `stopReason` (spec release 11, MA-64).

## Options considered

- **nflog for the count.** A `log group` on each drop sends every dropped packet to hostd, which would need a second netlink consumer and parse a message per packet; a counter per address in a dynamic set keeps the table the one source of the counts and is read in one call per set.
- **Count by polling conntrack's table.** A dropped connection is never confirmed, so the table never holds it.
- **Name the real destination of a gateway connection in hostd's line.** conntrack sees no link between the Machine's connection to the gateway and the gateway's connection out; joining them would need the gateway to tell hostd, which its own record already does on the same journal.
- **Keep the Machine desired running and only refrain from starting it.** A start by the caller would then change nothing, as the desired state is already running; setting it to stopped makes the caller's start the way back, and the status says what the host did.
- **A new event type for the stop.** A client skips a type it does not know and would miss the status change; a status event with `stopReason` reaches every client, and the fleet's log carries `machine.stopped` for operators.

## Consequences

- A host's journal grows by one line per finished Machine connection; the operator's journald limits bound it, and cluster-wide collection is a later decision.
- The bandwidth cap still only shapes: no rule of the rate counts tries.
- Joining hostd's line of a gateway connection to mica-egress's record is by the Machine's address and time, since mica-egress's record names no source port.
- A caller reads `stopReason` only from a server of release 11 or later; an earlier one never stops a Machine for its egress.
- That the record and the stop work on a real host, with real conntrack and nft, is checked on the owner's PC.

## Signs the decision was wrong

- Legitimate Machines are stopped at the default most, or abusive ones send mail long before a stop.
- The journal loses lines to ENOBUFS at a host's normal rate of connections, so the listener needs a larger buffer or a sampled record.
- Callers need the real destination of gateway connections in hostd's line, so mica-egress's record has to carry the Machine's source port or hostd has to join them.
