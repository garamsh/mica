# install-test-lib.sh is sourced by a plugin's install-test.sh: it runs the plugin's install.sh as a
# build runs it, its options as variables, with only the commands it needs on PATH, a stand-in curl
# that serves files the test put in place of the network, a stand-in apt-get that logs its
# arguments, and the prefix and the root (MICA_PLUGIN_ROOT) in a temporary directory.
# shellcheck shell=bash
# shellcheck disable=SC2154 # feature is the sourcing test's Feature directory

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/tools" "$work/bin" "$work/serve"

fail() { echo "install-test: $*" >&2; exit 1; }

for tool in bash sh env find sort tar comm cut tac rm mkdir mktemp dirname cat ln ls chmod awk grep head tr \
  sha256sum uname sed gzip stat; do
  ln -s "$(command -v "$tool")" "$work/tools/$tool"
done

# The stand-in curl writes the file served at a URL, $work/serve/<the URL with / and : as _>, logs
# the URL, and fails as a 404 does for one not served.
cat >"$work/bin/curl" <<'STUB'
#!/bin/sh
out=; url=
while [ $# -gt 0 ]; do
  case $1 in -o) out=$2; shift 2 ;; -*) shift ;; *) url=$1; shift ;; esac
done
echo "$url" >>"$LOG.curl"
file=$SERVE/$(echo "$url" | tr '/:' '__')
[ -f "$file" ] || { echo "curl stand-in: 404 $url" >&2; exit 22; }
cat "$file" >"$out"
STUB
cat >"$work/bin/apt-get" <<'STUB'
#!/bin/sh
echo "$*" >>"$LOG.apt"
STUB
chmod +x "$work/bin/"*

# serve puts the file $2 at the URL $1.
serve() { cp "$2" "$work/serve/$(echo "$1" | tr '/:' '__')"; }

# sha256 prints the SHA-256 of the file $1.
sha256() { sha256sum "$1" | cut -d' ' -f1; }

# run installs the Feature in the directory $feature into a new prefix with the variables given and
# PATH $path (the stand-ins by default); it prints the prefix and leaves the URLs fetched in
# $work/log.curl and the apt-get calls in $work/log.apt.
run() {
  local prefix path=${path:-$work/bin:$work/tools}
  prefix=$(mktemp -d "$work/prefix.XXXX")
  : >"$work/log.curl"; : >"$work/log.apt"
  (
    cd "$feature"
    env -i PATH="$path" LOG="$work/log" SERVE="$work/serve" TMPDIR="$work" PREFIX="$prefix" \
      MICA_PLUGIN_ROOT="$prefix" "$@" bash ./install.sh >"$work/out" 2>&1
  ) || { cat "$work/out" >&2; return 1; }
  echo "$prefix"
}

must_fail() {
  local what=$1; shift
  if run "$@" >/dev/null 2>&1; then fail "$what was installed"; fi
}

# check_feature checks that devcontainer-feature.json names its directory as its id, a version and
# exactly the options $@, and none of the members a plugin layer cannot carry (ADR 0152 item 3).
check_feature() {
  python3 -I - "$feature/devcontainer-feature.json" "$@" <<'PY' || fail "$feature/devcontainer-feature.json is not a Feature a plugin can be built from"
import json, os, sys
path, options = sys.argv[1], set(sys.argv[2:])
m = json.load(open(path))
problems = []
if m.get("id") != os.path.basename(os.path.dirname(path)):
    problems.append("its id is not its directory's name")
if not m.get("version"):
    problems.append("it has no version")
if set(m.get("options", {})) != options:
    problems.append(f"its options are not {sorted(options)}, which install.sh reads")
refused = ["entrypoint", "mounts", "privileged", "capAdd", "securityOpt", "init", "onCreateCommand",
           "updateContentCommand", "postCreateCommand", "postStartCommand", "postAttachCommand"]
problems += ["it sets " + k for k in refused if m.get(k) not in (None, False)]
if problems:
    sys.exit(path + ": " + "; ".join(problems))
PY
}

# script writes an executable $1 that prints $2.
script() { mkdir -p "$(dirname "$1")"; printf '#!/bin/sh\necho "%s"\n' "$2" >"$1"; chmod +x "$1"; }
