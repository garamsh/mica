#!/bin/sh
# Before @PACKAGE@ is removed (ADR 0080): dpkg runs it as `remove`, rpm as `0`, and pacman, which
# runs it only for a removal, as `<old version>`, which is `<pkgver>-<pkgrel>` and starts with a
# digit (ADR 0086); an upgrade's `upgrade` or `1` stops nothing. It disables and stops the package's
# units. Stopping micad leaves the Machines running: their supervisors are outside its cgroup.
set -e
units=@UNITS@
case "$1" in
  remove | 0 | [0-9]*-*) ;;
  *) exit 0 ;;
esac
if [ -n "$units" ] && [ -d /run/systemd/system ]; then
  # shellcheck disable=SC2086
  systemctl disable --now $units
fi
