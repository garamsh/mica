# ADR 0237: micad reads a layer from a directory of blobs the node holds, after the registry says the repository holds it

> Status: accepted
> Date: 2026-12-27

## Context

On a Kubernetes node containerd has pulled a Pod's image for the kubelet just before `micad` pulls it, so every layer crosses the network twice (garamsh/mica#1449). [ADR 0001](./0001-micad-is-a-containerd-like-microvm-runtime-that-does-not-know-gaon.md) keeps container runtimes out of `micad`. containerd's content store keeps each blob it holds as `blobs/sha256/<hex>`, the layout of an OCI image layout.

Alternatives: the node agent reads the blob and hands it to `micad` over the runtime API, which adds a streaming call that carries gigabytes a second time on the node and ties every client that wants the saving to writing one; `micad` asking containerd through its API, which ADR 0001 rules out; and `micad` reading a directory laid out as the OCI specification lays blobs out, which names no runtime.

## Decision

The node agent hands nothing over. `micad` takes a directory, `registry.layer_directory`, holding `blobs/sha256/<hex>`, and reads a layer from it when the file is a regular one of the manifest's size and the registry, asked with the pull's credentials, says the image's repository holds that digest. The manifest and the config still come from the registry, and the bytes read are checked against the digest as fetched ones are; a layer that does not verify is fetched from the registry. The chart's `node.containerdContentDir`, empty by default, mounts containerd's content store read-only into each handler's `micad` and names it.

## Consequences

- With the setting on, a layer containerd holds costs one `HEAD` of the registry and no download.
- A missing file, one of another size, a symbolic link and a registry that does not answer for the blob all leave the layer to be fetched as before.
- The check that the repository holds the blob rests on the registry being honest about its own repositories. A registry the person who makes a Pod controls can answer for a digest it does not have, and `micad` would then give that Pod's VM a layer another pull brought to the node, to anyone who knows its digest. containerd's default content sharing gives a container the same. A node where that matters leaves the setting off.
- containerd configured to discard unpacked layers holds none, and the setting saves nothing there.

## Signs the decision was wrong

- Nodes with the setting on still fetch every layer: what containerd holds is not what `micad` asks for, or its store is not where the setting points.
- A tenant reads a layer it could not have pulled.
