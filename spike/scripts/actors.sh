#!/bin/bash
# Question 3, two actors on one pointer. Usage: actors.sh fc|ch <rounds> <stack...>
. "$(dirname "$0")/lib.sh"; n=w$1; vm_start "$n" "$1" 1024 3; k=$1 R=$2; shift 2
for s in "$@"; do for r in $(seq "$R"); do echo "# $k $s round $r load $(cut -d' ' -f1 /proc/loadavg)"
  g "$n" 'pkill -x xapp; pkill -x wlapp; pkill -x xcap; pkill -x wlcap; pkill -x inputd; pkill openbox; pkill x11vnc; pkill -x Xvfb; pkill -x Xorg; pkill -x sway; pkill systemd-udevd; sleep .5; rm -rf /tmp/.X11-unix/* /tmp/.X1-lock /run/user/0/wayland*'; g "$n" "ARB='-arb 500' /t/desk.sh $s"; h "$n" actors 8
done; done; vm_stop "$n"
