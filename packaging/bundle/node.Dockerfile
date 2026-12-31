# The node agent image of the install bundle's chart (ADR 0120 item 4, ADR 0178): mica-node and, in
# the same image, each handler's micad with its supervisor, the guest kernel and initrds and the VMMs
# those handlers boot Machines on, and mica, which renders each handler's configuration over the
# image's guest.json and vmm.json files at the Pod's start. It holds what the release's packages install, extracted without
# their maintainer scripts, at the paths the packages use, so the handlers' configuration names one
# set of paths on a desktop and in a cluster. packaging/bundle/images.sh builds it from a context
# that holds mica-node, mica-device-reader and the release's .deb files.
#
# Moved by: the PM, as image/builder/Dockerfile, when an advisory is published for a package below.

# ubuntu:24.04, the index digest of its multi-platform manifest list.
FROM ubuntu@sha256:2198e4c65076e9cb0b3d695219df667c0e3b0072da64ca3c2648aca17dcecaf5

# APT_RETRY, timeout and Error-Mode as in image/builder/Dockerfile.
# Ubuntu's archive snapshot of this instant, as image/builder/Dockerfile: the base has no CA bundle,
# so the first install skips the check of the server's certificate; apt verifies the signed index
# and every package against the archive keyring. e2fsprogs is what micad's package depends on.
ARG APT_RETRY="-o Acquire::Retries=10 -o Acquire::Retries::Delay::Maximum=60"
ARG SNAPSHOT=20261113T000000Z
RUN rm -f /etc/apt/sources.list.d/ubuntu.sources /etc/apt/sources.list \
 && printf 'Types: deb\nURIs: https://snapshot.ubuntu.com/ubuntu/%s\nSuites: noble noble-updates noble-security\nComponents: main universe\nSigned-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\nCheck-Valid-Until: no\n' "$SNAPSHOT" >/etc/apt/sources.list.d/snapshot.sources \
 && timeout --verbose 900 apt-get $APT_RETRY -o APT::Update::Error-Mode=any -o Acquire::https::Verify-Peer=false update \
 && timeout --verbose 900 apt-get $APT_RETRY -o Acquire::https::Verify-Peer=false install --yes --no-install-recommends ca-certificates=20260816ubuntu0.24.04.2 \
 && timeout --verbose 900 apt-get $APT_RETRY install --yes --no-install-recommends e2fsprogs=1.47.0-2.4~exp1ubuntu4.1 \
 && rm -rf /var/lib/apt/lists/* /var/log/apt /var/log/dpkg.log /var/log/alternatives.log /var/cache/ldconfig/aux-cache

# The packages of micad, mica, its guest files and its two VMMs: only their files, and dpkg's database is
# not told of them.
COPY debs/ /tmp/debs/
RUN set -e; for p in micad mica mica-guest mica-vmm-firecracker mica-vmm-cloud-hypervisor; do \
      set -- /tmp/debs/"$p"_*.deb; [ "$#" -eq 1 ] && [ -f "$1" ]; dpkg-deb -x "$1" /; \
    done; rm -rf /tmp/debs
COPY mica-node /usr/bin/mica-node
# Its directory is the root of the confined process that runs it, so nothing else goes there
# (host/internal/devices/confine).
COPY mica-device-reader /usr/libexec/mica/device-reader/mica-device-reader
