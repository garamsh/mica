#!/bin/bash
# Question 1: guest to host transport. Both VMMs at once, one 2-vCPU VM each, 15 s a case, 3 rounds.
. "$(dirname "$0")/lib.sh"; export SHM_OFF=2097152
one() { local k=$1 n=t$1 f=/dev/shm/drv-$1; truncate -s 96M "$f"; vm_start "$n" "$k" 768 2 "$f"
  g "$n" 'ndctl create-namespace -f -e namespace0.0 -m devdax -M mem -a 2M >/dev/null; pkill -f "gtool xfer"; sleep .2'; bg "$n" xfer env SHM_LEN=67108864 /t/gtool xfer; sleep .5
  for r in 1 2 3; do echo "# $k round $r load $(cut -d' ' -f1 /proc/loadavg)"
    while read -r b fps cnt shm; do c0=$(cpu "$(cat "$W/run/$n/pid")"); t0=$(date +%s%N); h "$n" xfer "$b" "$fps" "$cnt" ${shm:+"$f"}; echo "  vmm cpu $(( ( $(cpu "$(cat "$W/run/$n/pid")") - c0 ) * 1000000000 / (($(date +%s%N) - t0) / 10) / 10 ))%"
    done <<<"8294400 30 450
8294400 60 900
3110400 60 900
1920000 60 900
65536 60 900
4096 60 900
8294400 0 3000
8294400 30 450 s
8294400 60 900 s
1920000 60 900 s
8294400 0 6000 s"
  done; vm_stop "$n"; rm -f "$f"; }
one fc >"$W/transport.fc" 2>&1 & one ch >"$W/transport.ch" 2>&1 & wait
