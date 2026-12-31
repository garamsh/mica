#!/usr/bin/env bash
# install-test.sh runs each engine Feature's install.sh (plugins/engines/*/install.sh) as a build
# runs it, its options as variables, with a stand-in curl in front of PATH that serves a stand-in
# of the vendor's download instead of the network, and the prefix pointed into a temporary
# directory. For each Feature it checks the binary kept under <prefix>/lib/<id>/<release> and
# linked from <prefix>/bin, the URL fetched for the default and for a pinned version, that no
# temporary directory is left behind, and that a version that is no release, a download that fails
# and a binary that reports another release than the one pinned each fail the install. It also
# checks that each devcontainer-feature.json names its directory as its id, a version and the
# options install.sh reads, and none of the members a plugin layer cannot carry (ADR 0152 item 3).
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() { echo "install-test: $*" >&2; exit 1; }

mkdir -p "$work/bin"
# The stand-in curl writes the file a URL names as the vendor would serve it: Claude Code's
# installer, which installs a stand-in binary into $HOME as the real one does, or a Codex release's
# tarball. It logs each URL, and fails every download when FAIL_DOWNLOADS is set.
cat >"$work/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
out=; url=
while [ $# -gt 0 ]; do
  case $1 in
    -o) out=$2; shift 2 ;;
    -*) shift ;;
    *) url=$1; shift ;;
  esac
done
echo "$url" >>"$LOG"
[ -z "${FAIL_DOWNLOADS:-}" ] || exit 22
case $url in
  https://claude.ai/install.sh)
    cat >"$out" <<'INSTALLER'
#!/bin/bash
set -e
v=$1; case $v in stable | latest) v=${REPORTED:-2.0.14} ;; esac
mkdir -p "$HOME/.local/share/claude/versions" "$HOME/.local/bin"
printf '#!/bin/sh\necho "%s (Claude Code)"\n' "${REPORTED:-$v}" >"$HOME/.local/share/claude/versions/$v"
chmod +x "$HOME/.local/share/claude/versions/$v"
ln -sfn "$HOME/.local/share/claude/versions/$v" "$HOME/.local/bin/claude"
INSTALLER
    ;;
  https://github.com/openai/codex/releases/*)
    asset=$(basename "$url" .tar.gz)
    v=${url#*/download/rust-v}; v=${v%%/*}
    case $url in */latest/*) v=${REPORTED:-0.46.0} ;; esac
    d=$(mktemp -d)
    printf '#!/bin/sh\necho "codex-cli %s"\n' "${REPORTED:-$v}" >"$d/$asset"
    chmod +x "$d/$asset"
    tar -czf "$out" -C "$d" "$asset"
    rm -rf "$d"
    ;;
  *) echo "curl stand-in: no download for $url" >&2; exit 22 ;;
esac
STUB
chmod +x "$work/bin/curl"

arch=$(uname -m)
case $arch in amd64) arch=x86_64 ;; arm64) arch=aarch64 ;; esac

# run installs the Feature $1 into a new prefix with VERSION $2 (empty for the default) and the
# rest as extra variables; it prints the prefix and leaves the log of URLs in $work/log.
run() {
  local id=$1 version=$2; shift 2
  local prefix tmp
  prefix=$(mktemp -d "$work/prefix.XXXX")
  tmp=$(mktemp -d "$work/tmp.XXXX")
  : >"$work/log"
  (
    cd "$here/$id"
    env PATH="$work/bin:$PATH" LOG="$work/log" TMPDIR="$tmp" PREFIX="$prefix" \
      ${version:+VERSION="$version"} "$@" ./install.sh >"$work/out" 2>&1
  ) || { cat "$work/out" >&2; return 1; }
  [ -z "$(ls -A "$tmp")" ] || fail "$id left $(ls -A "$tmp") in its temporary directory"
  echo "$prefix"
}

# check_installed checks that $1's prefix $2 holds the binary $3 of release $4, and that the URL $5
# was the one fetched.
check_installed() {
  local id=$1 prefix=$2 bin=$3 release=$4 url=$5
  [ -x "$prefix/lib/$id/$release/$bin" ] || fail "$id: no $prefix/lib/$id/$release/$bin"
  [ "$(readlink "$prefix/bin/$bin")" = "$prefix/lib/$id/$release/$bin" ] || fail "$id: $prefix/bin/$bin does not link to the release"
  "$prefix/bin/$bin" --version | grep -q "$release" || fail "$id: the installed binary does not report $release"
  [ "$(cat "$work/log")" = "$url" ] || fail "$id: fetched $(cat "$work/log"), not $url"
}

# must_fail runs the install of $1 and fails the test when it succeeds.
must_fail() {
  local what=$1; shift
  if run "$@" >/dev/null 2>&1; then fail "$what was installed"; fi
}

p=$(run claude-code "")
check_installed claude-code "$p" claude 2.0.14 https://claude.ai/install.sh
p=$(run claude-code 2.0.9)
check_installed claude-code "$p" claude 2.0.9 https://claude.ai/install.sh
must_fail "claude-code with a version that is no release" claude-code '2.0;rm'
must_fail "claude-code whose download fails" claude-code "" FAIL_DOWNLOADS=1
must_fail "claude-code whose installer installed another release than the one pinned" claude-code 2.0.9 REPORTED=2.0.8

p=$(run codex "")
check_installed codex "$p" codex 0.46.0 "https://github.com/openai/codex/releases/latest/download/codex-$arch-unknown-linux-musl.tar.gz"
p=$(run codex 0.40.1)
check_installed codex "$p" codex 0.40.1 "https://github.com/openai/codex/releases/download/rust-v0.40.1/codex-$arch-unknown-linux-musl.tar.gz"
must_fail "codex with a version that is no release" codex '../x'
must_fail "codex whose download fails" codex "" FAIL_DOWNLOADS=1
must_fail "codex whose release holds a binary of another release" codex 0.40.1 REPORTED=0.40.0

for f in "$here"/*/devcontainer-feature.json; do
  python3 -I - "$f" <<'PY' || fail "$f is not a Feature a plugin can be built from"
import json, os, sys
path = sys.argv[1]
m = json.load(open(path))
problems = []
if m.get("id") != os.path.basename(os.path.dirname(path)):
    problems.append("its id is not its directory's name")
if not m.get("version"):
    problems.append("it has no version")
if set(m.get("options", {})) != {"version", "prefix"}:
    problems.append("its options are not version and prefix, which install.sh reads")
if m.get("customizations", {}).get("mica", {}).get("engine") is not True:
    problems.append("it does not say that it is an engine")
refused = ["entrypoint", "mounts", "privileged", "capAdd", "securityOpt", "init", "onCreateCommand",
           "updateContentCommand", "postCreateCommand", "postStartCommand", "postAttachCommand"]
problems += ["it sets " + k for k in refused if m.get(k) not in (None, False)]
if problems:
    sys.exit(path + ": " + "; ".join(problems))
PY
done

echo "install-test: $(ls -d "$here"/*/ | wc -l) engine Features installed with their default and a pinned version, and refused a bad version, a failed download and a mismatched release"
