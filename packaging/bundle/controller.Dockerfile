# The image of mica-controller, the install bundle chart's controller and admission webhook (ADR 0120
# item 4, ADR 0178): the binary and a CA bundle, which its check of an image's registry reads.
# packaging/bundle/images.sh builds it from a context that holds mica-controller.
#
# Moved by: the PM, as image/builder/Dockerfile, when an advisory is published for the package below.

# ubuntu:24.04, the index digest of its multi-platform manifest list.
FROM ubuntu@sha256:2198e4c65076e9cb0b3d695219df667c0e3b0072da64ca3c2648aca17dcecaf5

# APT_RETRY, the archive snapshot and the first install as in node.Dockerfile.
ARG APT_RETRY="-o Acquire::Retries=10 -o Acquire::Retries::Delay::Maximum=60"
ARG SNAPSHOT=20261113T000000Z
RUN rm -f /etc/apt/sources.list.d/ubuntu.sources /etc/apt/sources.list \
 && printf 'Types: deb\nURIs: https://snapshot.ubuntu.com/ubuntu/%s\nSuites: noble noble-updates noble-security\nComponents: main universe\nSigned-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\nCheck-Valid-Until: no\n' "$SNAPSHOT" >/etc/apt/sources.list.d/snapshot.sources \
 && timeout --verbose 900 apt-get $APT_RETRY -o APT::Update::Error-Mode=any -o Acquire::https::Verify-Peer=false update \
 && timeout --verbose 900 apt-get $APT_RETRY -o Acquire::https::Verify-Peer=false install --yes --no-install-recommends ca-certificates=20260816ubuntu0.24.04.2 \
 && rm -rf /var/lib/apt/lists/* /var/log/apt /var/log/dpkg.log /var/log/alternatives.log /var/cache/ldconfig/aux-cache

COPY mica-controller /usr/bin/mica-controller
USER 65532:65532
ENTRYPOINT ["/usr/bin/mica-controller"]
