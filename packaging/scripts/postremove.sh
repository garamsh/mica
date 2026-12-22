#!/bin/sh
# After @PACKAGE@ is removed or replaced by an upgrade (ADR 0080), or removed by pacman (ADR 0086):
# systemd forgets the units that went.
set -e
if [ -d /run/systemd/system ]; then
  systemctl daemon-reload
fi
