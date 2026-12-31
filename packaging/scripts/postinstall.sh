#!/bin/sh
# After an install or an upgrade of @PACKAGE@ (ADR 0080). dpkg runs it as `configure [<old version>]`,
# rpm as `<count>`, where a count of 2 or more is an upgrade, and pacman as `<new version>` after an
# install and `<new version> <old version>` after an upgrade, where a version is `<pkgver>-<pkgrel>`
# and starts with a digit (ADR 0086). It applies the package's sysctl.d file, by name so that a file
# of /etc/sysctl.d of that name wins (ADR 0087), reloads systemd and, on an upgrade, restarts the
# units that run: its own, and the units of other packages that read what it installs, which a VMM
# package's upgrade restarts and its removal leaves (ADR 0090). A restart keeps the Machines running.
# A unit is never enabled or started here; that is the operator's, once it is configured.
set -e
units=@UNITS@
restarts=@RESTARTS@
sysctl=@SYSCTL@
upgrade=
case "$1" in
  configure) [ -n "$2" ] && upgrade=1 ;;
  [0-9]*-*) [ -n "$2" ] && upgrade=1 ;;
  [2-9] | [1-9][0-9]*) upgrade=1 ;;
esac
if [ -d /run/systemd/system ]; then
  if [ -n "$sysctl" ]; then
    /usr/lib/systemd/systemd-sysctl "$sysctl"
  fi
  systemctl daemon-reload
  if [ -e /sys/fs/cgroup/mica-vmm/cgroup.kill ]; then echo 1 >/sys/fs/cgroup/mica-vmm/cgroup.kill; fi
  if [ -n "$upgrade" ] && [ -n "$units$restarts" ]; then
    # shellcheck disable=SC2086
    systemctl try-restart $units $restarts
  fi
fi
