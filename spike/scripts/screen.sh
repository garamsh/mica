#!/bin/bash
# Questions 2, 3 and 4 on one VMM. Usage: screen.sh fc|ch <seconds a case> <rounds> <stack...>
. "$(dirname "$0")/lib.sh"; k=$1 S=$2 R=$3; shift 3; n=s$k$1; f=/dev/shm/drv-$n; truncate -s 96M "$f"; export SHM_OFF=2097152 SHM_LEN=67108864
restart() { g "$n" 'pkill -x xapp; pkill -x xcap; pkill -x wlapp; pkill -x wlcap; pkill -x inputd; pkill x11vnc; pkill -x socat -f VSOCK-LISTEN:5900; pkill openbox; pkill -x Xvfb; pkill -x Xorg; pkill -x sway; pkill systemd-udevd; sleep .5; rm -rf /tmp/.X11-unix/* /tmp/.X1-lock /run/user/0/wayland* /run/user/0/sway*' >/dev/null; g "$n" "$1 /t/desk.sh $2"; }
vm_start "$n" "$k" 1536 4 "$f"; g "$n" 'ndctl create-namespace -f -e namespace0.0 -m devdax -M mem -a 2M >/dev/null'
SH="CAPENV='SHM_DEV=/dev/dax0.0 SHM_LEN=67108864'"
for s in "$@"; do for r in $(seq "$R"); do echo "# $k $s round $r load $(cut -d' ' -f1 /proc/loadavg)"
  echo "## view: a 800x600 window changing 30 times a second"; restart "" "$s -period 33"
  echo "raw damage, vsock"; h "$n" view "$S"; [ "$s" = xvfb ] && { echo x11vnc; h "$n" vncview "$S"; }
  restart "$SH" "$s -period 33"; echo "raw damage, shared memory"; h "$n" view "$S" "$f"
  if [ -n "${CODECS:-}" ] && [ "$s" = xvfb ]; then for c in $CODECS; do restart "CAPARG='-codec $c'" "$s -period 33"; echo "$c, vsock"; CODEC=$c h "$n" view "$S"; done; fi
  echo "## loop and input"; restart "$SH" "$s"; h "$n" loop "$S" "$f"; h "$n" input "$S"
  [ "$s" = xvfb ] && { h "$n" vncloop "$S"; h "$n" vncinput "$S"; }
  [ "$s" != sway240 ] && { restart "$SH ARB='-arb 500'" "$s"; echo "## a person takes over from an AI"; h "$n" actors 8; }
done; done; vm_stop "$n"; rm -f "$f"
