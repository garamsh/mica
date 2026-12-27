#!/usr/bin/env bash
# repository-upload-test.sh checks packaging/repository-upload.sh against a store in a folder, read
# through file:// addresses and written by an aws that copies into it, with indexes of the form
# repository.sh writes, signed by keys made here: a first run, the same files again, a release
# added, a file signed again with the same key and with another, indexes that do not list the
# truth, a file the store lost, and the order of the puts.
set -euo pipefail
export LC_ALL=C

here=$(cd "$(dirname "$0")" && pwd)
tool=$here/repository-upload.sh
work=$(mktemp -d)
# The keys are made in homes of their own, whose agents are stopped with them.
cleanup() {
  GNUPGHOME=$work/key-a gpgconf --kill gpg-agent 2>/dev/null || true
  GNUPGHOME=$work/key-b gpgconf --kill gpg-agent 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() { echo "repository-upload-test: $*" >&2; exit 1; }

for k in a b; do
  mkdir -m 700 "$work/key-$k"
  GNUPGHOME=$work/key-$k gpg --batch --quiet --passphrase '' --quick-generate-key "$k@example.test" ed25519 sign never 2>/dev/null
done

# The curl logs each address it reads whole; a HEAD is no reading. The aws logs each put.
mkdir "$work/bin"
REAL_CURL=$(command -v curl)
export REAL_CURL READS=$work/reads PUTS=$work/puts STORE_DIR=$work/store
cat >"$work/bin/curl" <<'STUB'
#!/usr/bin/env bash
head=
for a in "$@"; do
  case "$a" in
    -*I*) head=1 ;;
    file://*) [ -n "$head" ] || echo "${a#file://"$STORE_DIR"/apt/}" >>"$READS" ;;
  esac
done
exec "$REAL_CURL" "$@"
STUB
cat >"$work/bin/aws" <<'STUB'
#!/usr/bin/env bash
[ "$1" = configure ] && exit 0
src=${*: -2:1}
key=${*: -1}
dst=$STORE_DIR/${key#s3://bucket/mica/}
mkdir -p "$(dirname "$dst")"
cp "$src" "$dst"
echo "${key#s3://bucket/mica/apt/}" >>"$PUTS"
STUB
chmod +x "$work/bin/curl" "$work/bin/aws"
export PATH=$work/bin:$PATH
export STORE=file://$work/store RELEASES_ENDPOINT=https://s3.test RELEASES_BUCKET=bucket RELEASES_PREFIX=mica
export AWS_ACCESS_KEY_ID=id AWS_SECRET_ACCESS_KEY=secret

sum() { sha256sum "$1" | cut -d' ' -f1; }

# repo <dir> <key> <name=content>...: repositories of those packages, indexed and signed.
repo() {
  local d=$1 key=$2 pair f
  shift 2
  rm -rf "$d"
  mkdir -p "$d/deb" "$d/rpm/repodata"
  for pair in "$@"; do
    f=${pair%%=*}
    case $f in
      *.deb) printf '%s' "${pair#*=}" >"$d/deb/$f" ;;
      *) printf '%s' "${pair#*=}" >"$d/rpm/$f" ;;
    esac
  done
  export GNUPGHOME=$work/key-$key
  gpg --batch --export >"$d/mica.gpg"
  for f in mica.asc mica.repo mica.sources; do echo "$f" >"$d/$f"; done
  (
    cd "$d/deb"
    for f in *.deb; do
      printf 'Package: a\nFilename: ./%s\nSize: %s\nSHA256: %s\nSection: admin\n\n' "$f" "$(stat -c %s "$f")" "$(sum "$f")"
    done >Packages
    gzip -9n <Packages >Packages.gz
    { echo "Suite: stable"; echo "SHA256:"; for f in Packages Packages.gz; do echo " $(sum "$f") $(stat -c %s "$f") $f"; done; } >Release
    gpg --batch --yes --clearsign --output InRelease Release
    gpg --batch --yes --armor --detach-sign --output Release.gpg Release
  )
  (
    cd "$d/rpm"
    {
      echo '<?xml version="1.0" encoding="UTF-8"?>'
      echo '<metadata packages="0">'
      for f in *.rpm; do
        printf '<package type="rpm">\n  <name>a</name>\n  <checksum type="sha256" pkgid="YES">%s</checksum>\n  <location href="%s"/>\n</package>\n' "$(sum "$f")" "$f"
      done
      echo '</metadata>'
    } | gzip -9n >repodata/primary
    s=$(sum repodata/primary)
    mv repodata/primary "repodata/$s-primary.xml.gz"
    printf '<repomd>\n  <data type="primary">\n    <checksum type="sha256">%s</checksum>\n    <location href="repodata/%s-primary.xml.gz"/>\n  </data>\n</repomd>\n' "$s" "$s" >repodata/repomd.xml
    gpg --batch --yes --armor --detach-sign --output repodata/repomd.xml.asc repodata/repomd.xml
  )
}

# upload <dir>: one run, with the logs emptied first.
upload() {
  : >"$READS"
  : >"$PUTS"
  rm -f "$work/urls"
  "$tool" "$1" "$work/urls" >"$work/log" 2>&1 || { cat "$work/log" >&2; fail "the upload of $1 failed"; }
}
# read_packages, put_packages: the package files read whole and put by the last run.
read_packages() { grep -E '\.(deb|rpm)$' "$READS" | sort | tr '\n' ' '; }
put_packages() { grep -E '\.(deb|rpm)$' "$PUTS" | sort | tr '\n' ' '; }
# served <dir>: the store serves every file of <dir>.
served() {
  local f
  while read -r f; do
    cmp -s "$1/$f" "$STORE_DIR/apt/$f" || fail "the store does not serve $f of $1"
  done < <(cd "$1" && find . -type f)
}

one=(a_1.deb=deb-one a-1.rpm=rpm-one)
two=(a_2.deb=deb-two a-2.rpm=rpm-two)

repo "$work/r1" a "${one[@]}"
upload "$work/r1"
[ "$(put_packages)" = "deb/a_1.deb rpm/a-1.rpm " ] || fail "a first run did not put the packages: $(put_packages)"
served "$work/r1"
[ "$(grep -c . "$work/urls")" -eq "$(grep -c . "$PUTS")" ] || fail "the URLs are not those of the puts"
# packages, then each repository's indexes, its signed file after what it names
order=$(sed -E 's/[0-9a-f]{64}-//' "$PUTS" | tr '\n' ' ')
[ "$order" = "deb/a_1.deb rpm/a-1.rpm mica.asc mica.gpg mica.repo mica.sources deb/Packages deb/Packages.gz deb/Release deb/Release.gpg deb/InRelease rpm/repodata/primary.xml.gz rpm/repodata/repomd.xml rpm/repodata/repomd.xml.asc " ] \
  || fail "the order of the puts: $order"

repo "$work/r2" a "${one[@]}" "${two[@]}"
upload "$work/r2"
[ "$(read_packages)" = "deb/a_2.deb rpm/a-2.rpm " ] || fail "a release added: read more than its packages (absent ones): $(read_packages)"
[ "$(put_packages)" = "deb/a_2.deb rpm/a-2.rpm " ] || fail "a release added: put more or less than its packages: $(put_packages)"
served "$work/r2"

upload "$work/r2"
[ -z "$(read_packages)$(put_packages)" ] || fail "the same files again were read or put: $(read_packages)$(put_packages)"

# signed again, the same size: by the same key, and by another
repo "$work/r3" a "${one[@]}" a_2.deb=deb-two a-2.rpm=rpm-TWO
upload "$work/r3"
[ "$(put_packages)" = "rpm/a-2.rpm " ] || fail "a file of the same size and another content was not put alone: $(put_packages)"
served "$work/r3"

repo "$work/r4" b a_1.deb=deb-one a-1.rpm=rpm-ONE a_2.deb=deb-two a-2.rpm=rpm-2nd
upload "$work/r4"
[ "$(put_packages)" = "rpm/a-1.rpm rpm/a-2.rpm " ] || fail "files signed with another key were not put again: $(put_packages)"
[ "$(grep -c 'the published .* index cannot be used' "$work/log")" -eq 2 ] || fail "another key's indexes were taken"
served "$work/r4"

# the store lost a file the index lists, or serves it cut short
rm "$STORE_DIR/apt/deb/a_1.deb"
printf 'rpm' >"$STORE_DIR/apt/rpm/a-1.rpm"
upload "$work/r4"
[ "$(put_packages)" = "deb/a_1.deb rpm/a-1.rpm " ] || fail "a lost or cut file was not put: $(put_packages)"
served "$work/r4"

# an index that is not the one signed lists nothing
repo "$work/r5" b a_1.deb=deb-one a-1.rpm=rpm-ONE a_2.deb=deb-two a-2.rpm=rpm-2nd
printf 'x\n' >>"$STORE_DIR/apt/deb/Packages"
for f in "$STORE_DIR"/apt/rpm/repodata/*-primary.xml.gz; do
  gzip -dc "$f" | sed 's|<name>a</name>|<name>b</name>|' | gzip -9n >"$work/primary"
  cp "$work/primary" "$f"
done
upload "$work/r5"
[ "$(read_packages)" = "deb/a_1.deb deb/a_2.deb rpm/a-1.rpm rpm/a-2.rpm " ] || fail "packages of a changed index were not compared: $(read_packages)"
[ -z "$(put_packages)" ] || fail "served files were put: $(put_packages)"
echo "repository-upload-test: ok"
