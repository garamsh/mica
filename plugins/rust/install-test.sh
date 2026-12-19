#!/usr/bin/env bash
# install-test.sh runs the rust Feature's install.sh against stand-ins of static.rust-lang.org's
# rustup-init and its .sha256, and of apt-get. It checks that gcc and libc6-dev are asked of apt,
# that rustup-init runs with RUSTUP_HOME and CARGO_HOME under the prefix, the toolchain pinned,
# the minimal profile with rustfmt and clippy and the user's profile left alone, that cargo's caches
# are writable by every user, and that a version that is no Rust release and a rustup-init that does
# not match its SHA-256 fail the install, and the Feature's members.
set -euo pipefail
feature=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=../install-test-lib.sh
. "$feature/../install-test-lib.sh"

url=https://static.rust-lang.org/rustup/dist/x86_64-unknown-linux-gnu/rustup-init
# The stand-in rustup-init logs how it was run and makes rustc under CARGO_HOME.
cat >"$work/rustup-init" <<'STUB'
#!/bin/sh
echo "RUSTUP_HOME=$RUSTUP_HOME CARGO_HOME=$CARGO_HOME $*" >"$LOG.rustup"
mkdir -p "$CARGO_HOME/bin" "$RUSTUP_HOME"
printf '#!/bin/sh\necho "rustc stand-in"\n' >"$CARGO_HOME/bin/rustc"
chmod +x "$CARGO_HOME/bin/rustc"
STUB
serve "$url" "$work/rustup-init"
echo "$(sha256 "$work/rustup-init") *./rustup-init" >"$work/rustup-init.sha256"
serve "$url.sha256" "$work/rustup-init.sha256"

p=$(run)
[ "$(cat "$work/log.apt")" = $'update\ninstall -y --no-install-recommends gcc libc6-dev' ] || fail "apt-get ran as $(cat "$work/log.apt")"
[ "$(cat "$work/log.rustup")" = "RUSTUP_HOME=$p/rustup CARGO_HOME=$p/cargo -y --no-modify-path --profile minimal --default-toolchain 1.100.1 --component rustfmt --component clippy" ] \
  || fail "rustup-init ran as $(cat "$work/log.rustup")"
for cache in registry git; do
  [ "$(stat -c %a "$p/cargo/$cache")" = 1777 ] || fail "$p/cargo/$cache is not writable by every user"
done
run VERSION=1.99.0 >/dev/null
grep -q -- '--default-toolchain 1.99.0 ' "$work/log.rustup" || fail "the pinned toolchain was not asked for: $(cat "$work/log.rustup")"

must_fail "a version that is no Rust release" VERSION=stable
# A rustup-init that runs as well, but is not the one its SHA-256 names.
{ cat "$work/rustup-init"; echo "# another build"; } >"$work/tampered"
serve "$url" "$work/tampered"
must_fail "a rustup-init that does not match its SHA-256"
check_feature version

echo "install-test: the rust Feature asked apt for gcc and libc6-dev, ran rustup-init with its homes under the prefix and the toolchain pinned, and refused a bad version and a mismatched rustup-init"
