#!/bin/bash
# Question 6. Usage: sound.sh fc|ch <seconds> <rounds>
. "$(dirname "$0")/lib.sh"; n=p$1; vm_start "$n" "$1" 768 2; A=$W/bin/haudio
for q in 128 480; do for r in $(seq "$3"); do echo "# $1 quantum $q round $r load $(cut -d' ' -f1 /proc/loadavg)"; g "$n" "/t/sound.sh $q" | { [ "$r" = 1 ] && cat || cat >/dev/null; }
  "$A" "$W/run/$n/vsock" out "$2" "$q"; "$A" "$W/run/$n/vsock" in "$2" "$q"; g "$n" 'pkill -TERM -x audio -f "audio rec"; pkill -INT -f "audio rec"; sleep .3; cat /tmp/rec.log'; done; done; vm_stop "$n"
