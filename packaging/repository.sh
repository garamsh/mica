#!/bin/bash
# Builds the signed package repositories of one release (ADR 0080) from the .deb and .rpm files in
# <packages> into <out>:
#
#   deb/            an apt repository in the flat form: the .deb files, Packages, Packages.gz, and
#                   Release signed as InRelease and Release.gpg
#   rpm/            a dnf repository: the .rpm files signed with rpmsign, repodata/ written by
#                   createrepo_c, and repodata/repomd.xml.asc
#   mvmd.asc        the public key, armored, which a dnf .repo file names
#   mvmd.gpg        the same key, binary, the keyring an apt source names with signed-by
#   mvmd.repo       the dnf .repo file
#   mvmd.sources    the apt source, in the deb822 form
#
# The key is the OpenPGP secret key, armored, in the environment variable PACKAGES_SIGNING_KEY, and
# its passphrase, if it has one, in PACKAGES_SIGNING_PASSPHRASE: a workflow that runs it passes the
# repository's secrets of the same names. The key is imported into a GNUPGHOME of its own, which
# is removed on exit, and never written anywhere else. <base-url> is where <out> is served; the
# .repo file and the apt source name it.
#
# Usage: repository.sh <packages> <out> <base-url>
# It needs gpg, gpgv, dpkg-scanpackages (dpkg-dev), rpmsign (rpm) and createrepo_c.
set -euo pipefail

if [ "$#" -ne 3 ]; then
  echo "usage: $0 <packages> <out> <base-url>" >&2
  exit 2
fi
packages=$(cd "$1" && pwd)
mkdir -p "$2"
out=$(cd "$2" && pwd)
base=${3%/}
for tool in gpg gpgv dpkg-scanpackages rpmsign createrepo_c; do
  command -v "$tool" >/dev/null || { echo "repository: $tool is not installed" >&2; exit 1; }
done
if [ -z "${PACKAGES_SIGNING_KEY:-}" ]; then
  echo "repository: PACKAGES_SIGNING_KEY is empty; it holds the armored OpenPGP secret key the repositories are signed with" >&2
  exit 1
fi
shopt -s nullglob
debs=("$packages"/*.deb)
rpms=("$packages"/*.rpm)
if [ "${#debs[@]}" -eq 0 ] || [ "${#rpms[@]}" -eq 0 ]; then
  echo "repository: $packages holds ${#debs[@]} .deb and ${#rpms[@]} .rpm file(s); both are needed" >&2
  exit 1
fi

GNUPGHOME=$(mktemp -d)
export GNUPGHOME
trap 'gpgconf --kill gpg-agent 2>/dev/null || true; rm -rf "$GNUPGHOME"' EXIT
pass=$GNUPGHOME/passphrase
printf '%s' "${PACKAGES_SIGNING_PASSPHRASE:-}" >"$pass"
printf '%s\n' "$PACKAGES_SIGNING_KEY" | gpg --batch --quiet --import
fprs=$(gpg --batch --with-colons --list-secret-keys | awk -F: '$1 == "fpr" { print $10 }')
primary=$(gpg --batch --with-colons --list-secret-keys | awk -F: '$1 == "sec" { n++ } END { print n + 0 }')
if [ "$primary" -ne 1 ]; then
  echo "repository: PACKAGES_SIGNING_KEY holds $primary secret key(s), not one" >&2
  exit 1
fi
fpr=$(printf '%s\n' "$fprs" | head -n 1)
sign=(gpg --batch --yes --pinentry-mode loopback --passphrase-file "$pass" --local-user "$fpr")
echo "repository: signing with the key $fpr" >&2

rm -rf "$out/deb" "$out/rpm"
mkdir -p "$out/deb" "$out/rpm"
gpg --batch --armor --export "$fpr" >"$out/mvmd.asc"
gpg --batch --export "$fpr" >"$out/mvmd.gpg"

# apt: a flat repository, whose Release lists the digests of the indexes and whose signature apt
# checks against the keyring of the source's signed-by.
cp "${debs[@]}" "$out/deb/"
(
  cd "$out/deb"
  dpkg-scanpackages --multiversion . /dev/null >Packages 2>/dev/null
  gzip -9n <Packages >Packages.gz
  {
    echo "Origin: mvmd"
    echo "Label: mvmd"
    echo "Suite: stable"
    echo "Codename: stable"
    echo "Architectures: amd64"
    echo "Date: $(LC_ALL=C date -u -R)"
    echo "SHA256:"
    for f in Packages Packages.gz; do
      echo " $(sha256sum "$f" | cut -d' ' -f1) $(stat -c %s "$f") $f"
    done
  } >Release
  "${sign[@]}" --clearsign --output InRelease Release
  "${sign[@]}" --armor --detach-sign --output Release.gpg Release
)

# dnf: each package signed, the metadata written over them and repomd.xml signed, so that dnf
# checks both with gpgcheck and repo_gpgcheck.
cp "${rpms[@]}" "$out/rpm/"
rpmsign --addsign \
  --define "_gpg_name $fpr" \
  --define "_gpg_path $GNUPGHOME" \
  --define "_gpg_sign_cmd_extra_args --batch --pinentry-mode loopback --passphrase-file $pass" \
  "$out"/rpm/*.rpm >/dev/null
createrepo_c --quiet "$out/rpm"
"${sign[@]}" --armor --detach-sign --output "$out/rpm/repodata/repomd.xml.asc" "$out/rpm/repodata/repomd.xml"

cat >"$out/mvmd.repo" <<EOF
[mvmd]
name=mvmd
baseurl=$base/rpm
enabled=1
gpgcheck=1
repo_gpgcheck=1
gpgkey=$base/mvmd.asc
EOF
cat >"$out/mvmd.sources" <<EOF
Types: deb
URIs: $base/deb/
Suites: ./
Signed-By: /usr/share/keyrings/mvmd.gpg
EOF

# What was written is checked with the public key alone, as a host checks it.
gpgv --keyring "$out/mvmd.gpg" "$out/deb/InRelease" 2>/dev/null
gpgv --keyring "$out/mvmd.gpg" "$out/deb/Release.gpg" "$out/deb/Release" 2>/dev/null
gpgv --keyring "$out/mvmd.gpg" "$out/rpm/repodata/repomd.xml.asc" "$out/rpm/repodata/repomd.xml" 2>/dev/null
echo "repository: ${#debs[@]} .deb and ${#rpms[@]} .rpm file(s) in $out, signed by $fpr and checked with its public key" >&2
