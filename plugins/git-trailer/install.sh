#!/usr/bin/env bash
# Installs the git-trailer plugin: a git hooks directory under <prefix>/lib/git-trailer/hooks that
# the system git configuration (<root>/etc/gitconfig) names as core.hooksPath. Its prepare-commit-msg
# adds the trailer lines COMMIT_TRAILERS names to each commit message, and every other hook git
# knows is a script that runs the repository's own hook of that name, so a repository's hooks keep
# working. git comes from the base's apt where the base lacks it.
set -euo pipefail

prefix=${PREFIX:-/usr/local}
root=${MVMD_PLUGIN_ROOT:-}
here=$(cd "$(dirname "$0")" && pwd)

fail() { echo "git-trailer: $*" >&2; exit 1; }

# apt_install installs the base's packages named with apt-get and then puts back what their scripts
# changed outside /usr, /opt and /etc, the trees a build drops (ADR 0152 item 3) and this Feature's
# own directory, since a plugin layer keeps only those and a build refuses any other write (ADR
# 0122 item 5). apt_options are given to each apt-get call. MVMD_PLUGIN_ROOT, empty in a build, is
# where that root is; the tests set it.
apt_options=()
apt_install() {
  local root=${MVMD_PLUGIN_ROOT:-} here prune=() p state
  command -v apt-get >/dev/null || fail "the base has no apt-get to install $*"
  here=$(cd "$(dirname "$0")" && pwd)
  for p in proc sys dev usr opt etc tmp run var/tmp var/run var/cache var/log var/lib/apt var/lib/dpkg \
    var/lib/rpm var/lib/dnf var/lib/yum lib/apk/db; do
    prune+=(-path "$root/$p" -o)
  done
  state=$(mktemp -d)
  outside() {
    find "$root/" -xdev \( "${prune[@]}" -path "$here" \) -prune -o \
      -printf '%p\t%y %m %U %G %s %T@ %l\n' | LC_ALL=C sort
  }
  outside >"$state/before"
  cut -f1 "$state/before" >"$state/before.paths"
  tar -cpf "$state/before.tar" --format=posix --no-recursion --verbatim-files-from -P -T "$state/before.paths"
  DEBIAN_FRONTEND=noninteractive apt-get "${apt_options[@]}" update
  DEBIAN_FRONTEND=noninteractive apt-get "${apt_options[@]}" install -y --no-install-recommends "$@"
  outside >"$state/after"
  cut -f1 "$state/after" >"$state/after.paths"
  LC_ALL=C comm -13 "$state/before.paths" "$state/after.paths" | tac | while IFS= read -r p; do
    rm -rf -- "$p"
  done
  LC_ALL=C comm -23 "$state/before" "$state/after" | cut -f1 >"$state/changed"
  if [ -s "$state/changed" ]; then
    tar -xpf "$state/before.tar" -P --no-recursion --verbatim-files-from -T "$state/changed"
  fi
  rm -rf "$state"
}

# The hooks of git 2.56 (githooks(5)) but the one this plugin uses itself. A hook a later git adds is
# not here until it is added.
passed=(applypatch-msg pre-applypatch post-applypatch pre-commit pre-merge-commit commit-msg post-commit
  pre-rebase post-checkout post-merge pre-push pre-receive update proc-receive post-receive post-update
  reference-transaction push-to-checkout pre-auto-gc post-rewrite sendemail-validate fsmonitor-watchman
  post-index-change p4-changelist p4-prepare-changelist p4-post-changelist p4-pre-submit)

command -v git >/dev/null || apt_install git

hooks=$prefix/lib/git-trailer/hooks
rm -rf "$hooks"
mkdir -p "$hooks"
install -m 0755 "$here/hooks/prepare-commit-msg" "$hooks/prepare-commit-msg"
for hook in "${passed[@]}"; do
  install -m 0755 "$here/hooks/pass-through" "$hooks/$hook"
done
mkdir -p "$root/etc"
git config --file "$root/etc/gitconfig" core.hooksPath "$hooks"
echo "git-trailer: hooks at $hooks, named by core.hooksPath in $root/etc/gitconfig"
