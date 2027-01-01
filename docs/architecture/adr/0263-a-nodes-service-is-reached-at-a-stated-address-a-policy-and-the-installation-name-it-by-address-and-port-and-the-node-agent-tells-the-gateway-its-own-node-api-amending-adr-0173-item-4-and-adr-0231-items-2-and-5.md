# ADR 0263: A node's service is reached at a stated address: a policy and the installation name it by address and port, and the node agent tells the gateway its own node API, amending ADR 0173 item 4 and ADR 0231 items 2 and 5

> Status: accepted
> Date: 2027-01-02

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- A Pod that goes through the egress gateway is to call a service of a node, the node API among them (`https://<node IP>:<port>`), with a connection's token.
- An `EgressPolicy` took DNS names only (ADR 0173 item 4), the gateway opened no address of the node it runs on, and it trusted the public certificate authorities alone for a destination.
- sluice takes an address with its port in a secret's hosts and a list of the node's services that may be reached, `hostServices` (garamsh/sluice ADR 0037), and certificate authorities of a destination's own, `--destination-ca-file` (garamsh/sluice ADR 0038), from v0.1.0-dev.18.

## Decision

1. **A host may be one address with its port.** `spec.hosts`, `spec.connections[].hosts` and `node.egressInternal` take `192.0.2.7:7443` or `[2001:db8::7]:7443`, in the grammar of sluice's `egressapi`. A range, a wildcard and an address without a port are refused. A `ModelProvider`'s host stays a DNS name.
2. **The node agent names one node service, its own node API.** `mica-node` writes the address and port in the table's `hostServices` only where the endpoint it tells callers is this node's own IP at the port the node API listens on. With a name, another address or no node API it writes none. An address the gateway would refuse there is left out and logged.
3. **Naming it there opens nothing by itself.** A Sandbox or Pod reaches it only where its policy's `hosts` and the installation's `node.egressInternal` both name the same address and port.
4. **A gateway before v0.1.0-dev.18 is given none of the new parts.** `mica-node` writes no `hostServices`, sends it no address and binds no connection that names one.
5. **The installation names the certificate authorities of a destination.** The chart's `gateway.destinationCAs`, each `hosts`, `configMap` and `key`, becomes `--destination-ca-file`. The ConfigMap is in the gateway's namespace and optional: without it the gateway starts and refuses those destinations alone. A CA the gateway has read stays until it restarts.

## Consequences

- Each node's address is listed in `node.egressInternal`, and in the policy that reaches it.
- The node API's certificate holds the node's IP, and its authority is listed in `gateway.destinationCAs`.
- The API server takes a bracketed IPv6 address in an `EgressPolicy` once the CRD follows sandbox-capabilities 1.0.0-rc.10, which MICA holds its copy equal to.
