# ADR 0235: A node names a registry's mirrors in keys of its own, the registry still says who may read, and a mirror gets no credential a call brings

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

micad pulls images from registries itself ([ADR 0001](./0001-micad-is-a-containerd-like-microvm-runtime-that-does-not-know-gaon.md)), so a mirror set in containerd's configuration does not apply to its pulls. An installation may already run a proxy near its nodes that its container runtime pulls through, and it may serve plain HTTP inside the installation's network.

A layer's download that broke failed the whole pull, and the next attempt fetched every layer again.

Alternatives:

- **Read containerd's `hosts.toml` layout** - rejected. It states capabilities, per-host certificates and client certificates, headers, path rewriting and skipping verification. micad would have to serve all of it or ignore part of a file that another program reads in full, and a chart value would be a second file format inside YAML.
- **Take the mirror's answer as the registry's** - rejected. A mirror that holds its own credential for a private repository would hand its images to a pull that has none, and the node would list them as anyone's.
- **Send a call's credentials to a mirror** - rejected. They are the secret of one registry, and a mirror is another server.
- **Restart a broken layer from its start** - rejected for a layer. A range request, where the server takes one, costs only what is missing.

## Decision

1. **The keys are micad's own.** `registry.mirrors` maps a registry host, as a repository names it, to base URLs tried in order, each `http://host[:port]` or `https://host[:port]`. The chart's `node.registryMirrors` sets it for every handler. A request to a mirror carries the registry's name as the `ns` query, as containerd's does, Docker Hub's names all as `docker.io`.
2. **The registry still says who may read.** Before a mirror is asked for an image, the registry is asked, with the pull's credentials, for the manifest the reference's digest names, and a refusal fails the pull. What that manifest or index names is not proof the repository holds it, since a repository can hold one that names another repository's content, so before a mirror is asked for a platform's manifest, a config or a layer the registry is asked whether the repository holds that digest. What it does not say it holds is asked of the registry alone. A mirror serves the rest by digest, each checked as before.
3. **A mirror's failure leaves the registry.** A mirror that does not answer with what was asked, or that sends nothing for 30 seconds, before it answers or in the middle of a body, is passed over for the next one and then the registry. A layer holding bytes of a mirror that does not verify is fetched again from the registry alone.
4. **A mirror gets no credential a call brings.** Over HTTPS it gets the node's own credential for the mirror's host, when the configuration has one. Over HTTP, which only an `http://` URL asks for, it gets none.
5. **A broken layer stream is resumed.** The next request asks for the rest by range, or, from a server without ranges, reads the layer again and drops what it has. A source that ends the stream three times in a row with nothing new is passed over, and the last source's third fails the pull. The same source is asked again after one second, and twice as long after each try that added nothing. No other layer is fetched again.
6. **The query of a URL is left out of errors and logs**, since a signed address to a registry's storage carries its signature there.

## Consequences

- A pull through a mirror still needs the registry to answer for the image's manifest and for each digest it names, one request each, so a mirror does not serve an image while its registry is down.
- The check rests on the registry being honest about its own repositories. A registry that the person who makes a Pod controls can say it holds a digest it does not, and a mirror that serves by digest alone then answers for it.
- A mirror that must fetch a whole blob before it sends its first byte, and takes longer than 30 seconds over it, is passed over.
- A mirror that accepts no connection, or no answer, costs its timeout at each request, since nothing remembers that it failed.
- A mirror with a certificate of a private authority needs that authority in `registry.ca_file`.

## Signs the decision was wrong

- Installations need a mirror under a path prefix, or one that stands in for a registry that is gone.
- Installations keep the same mirrors in `hosts.toml` and in micad's keys and the two drift.
