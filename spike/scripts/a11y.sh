#!/bin/bash
# Question 5: a saved Wikipedia article in Chromium on Xvfb. Usage: a11y.sh fc|ch <rounds>
. "$(dirname "$0")/lib.sh"; n=a$1; vm_start "$n" "$1" 2560 4
g "$n" '/t/desk.sh xvfb -size 100x100; pkill -x xapp; pkill x11vnc'
for r in $(seq "$2"); do echo "# $1 round $r load $(cut -d' ' -f1 /proc/loadavg)"
  C='chromium --no-sandbox --no-first-run --user-data-dir=/tmp/c --disable-gpu --force-renderer-accessibility --remote-debugging-port=9222'
  g "$n" 'pkill -f chromium; sleep 1; rm -rf /tmp/c'; bg "$n" cr env DISPLAY=:1 $C about:blank
  GT=90 g "$n" 'python3 /t/a11y_cdp.py file:///t/page.html 100 2>&1 | tail -6'
  g "$n" 'pkill -f chromium; pkill -f at-spi; sleep 1; rm -rf /tmp/c'
  bg "$n" cr env DISPLAY=:1 GTK_MODULES=gail:atk-bridge dbus-run-session -- bash -c "'gdbus call --session --dest org.a11y.Bus --object-path /org/a11y/bus --method org.freedesktop.DBus.Properties.Set org.a11y.Status IsEnabled \"<true>\"; $C file:///t/page.html#live & timeout 80 python3 /t/a11y_atspi.py 20 >/tmp/atspi.log 2>&1'"
  GT=100 g "$n" 'for i in $(seq 85); do grep -qE "update event|no " /tmp/atspi.log 2>/dev/null && break; sleep 1; done; cat /tmp/atspi.log; tail -3 /tmp/cr.log; rm -f /tmp/atspi.log'
done; g "$n" free -m; vm_stop "$n"
