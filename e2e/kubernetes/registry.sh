#!/usr/bin/env bash
# registry.sh starts the registry the kubernetes tests' images are pulled from, on this machine at
# registry.test:5443, and puts the images a file pins into it, so that no Pod of the tests
# asks an outside registry and one's rate limit fails no test. node.sh runs it as root, on a machine
# that is thrown away: it adds a name to /etc/hosts and a certificate to the system's trust, which
# containerd reads when it starts.
#
#   registry.sh <dir> [<file>]
#
# <file> names the images as registry.test:5443/library/<name>@<digest>, cluster_test.go without it.
# <dir> keeps the registry's release and what it serves; ci keeps it between runs, so an image
# already in it is not asked of anyone again. An image is named by its digest, which the registry
# and every client check.
#
# The registry is distribution's release, checked against the SHA-256 the release lists. The GitHub
# Advisory Database lists no advisory for the version. Moved by: the PM, with tooling/k3s/fetch.sh.
set -euo pipefail

REGISTRY_VERSION=3.1.5
REGISTRY_SHA256=7f3a513972b879e16d3dda6f95699b71504c953f27516894c76c025472c1808b

if [ "$#" -ne 1 ] && [ "$#" -ne 2 ]; then
  echo "usage: $0 <dir> [<file>]" >&2
  exit 2
fi
pins=${2:-$(dirname "$0")/cluster_test.go}
mkdir -p "$1/dl" "$1/data"
dir=$(cd "$1" && pwd)
address=registry.test:5443
run=$(mktemp -d /run/mica-e2e-registry.XXXXXX)

archive=$dir/dl/registry_${REGISTRY_VERSION}_linux_amd64.tar.gz
if ! echo "$REGISTRY_SHA256  $archive" | sha256sum --check --status 2>/dev/null; then
  curl --fail --silent --show-error --location --connect-timeout 30 --retry 7 --retry-all-errors \
    --output "$archive" "https://github.com/distribution/distribution/releases/download/v$REGISTRY_VERSION/${archive##*/}"
  echo "$REGISTRY_SHA256  $archive" | sha256sum --check --status ||
    { echo "registry.sh: ${archive##*/} has not the pinned SHA-256" >&2; exit 1; }
fi
# Installed as k3s is: /run, where the rest goes, is mounted noexec on Ubuntu.
tar -xzf "$archive" -C /usr/local/bin --no-same-owner registry

openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj /CN=registry.test \
  -addext subjectAltName=DNS:registry.test -keyout "$run/tls.key" -out "$run/tls.crt" 2>/dev/null
install -m 0644 "$run/tls.crt" /usr/local/share/ca-certificates/mica-e2e-registry.crt
update-ca-certificates >/dev/null
echo '127.0.0.1 registry.test' >>/etc/hosts
cat >"$run/config.yml" <<EOF
version: 0.1
storage:
  filesystem:
    rootdirectory: $dir/data
http:
  addr: 127.0.0.1:5443
  tls:
    certificate: $run/tls.crt
    key: $run/tls.key
EOF
# A unit, so that it serves the tests after node.sh has returned. It exports no trace.
systemd-run --quiet --unit=mica-e2e-registry --setenv=OTEL_TRACES_EXPORTER=none /usr/local/bin/registry serve "$run/config.yml"
curl --fail --silent --show-error --retry 30 --retry-delay 1 --retry-connrefused "https://$address/v2/" >/dev/null

# holds <repository@digest> answers whether the registry here has the manifest; it takes an index
# only with all the manifests the index names.
holds() { skopeo inspect --raw "docker://$address/$1" >/dev/null 2>&1; }

copy() { skopeo copy --quiet --retry-times 5 --all --preserve-digests "docker://$1" "docker://$address/$2"; }

# seed <name@digest> copies the image from the first source that gives it.
seed() {
  local source
  for source in mirror.gcr.io/library public.ecr.aws/docker/library docker.io/library; do
    if copy "$source/$1" "library/${1%@*}:pinned"; then
      echo "registry.sh: $1 copied from $source"
      return
    fi
  done
  echo "registry.sh: no source gave $1" >&2
  return 1
}

images=$(grep -oE "$address/library/[a-z]+@sha256:[0-9a-f]{64}" "$pins")
for ref in $images; do
  image=${ref##*/}
  if holds "library/$image"; then
    echo "registry.sh: $image is kept from an earlier run"
  else
    seed "$image"
  fi
  # The same image under a second repository, which node.sh pulls it by, so that the name containerd
  # knows it from is not the one the tests give it.
  holds "source/$image" || copy "$address/library/$image" "source/${image%@*}:pinned"
  holds "source/$image" || { echo "registry.sh: the registry does not serve source/$image" >&2; exit 1; }
done
