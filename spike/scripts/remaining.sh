#!/bin/bash
# The cases the first session did not reach, two VMs at a time (up to 8 small ones in restore.sh).
# RUN is put before each heavy job, for a machine that limits them. Usage: W=<scratch> [RUN=...] remaining.sh
cd "$(dirname "$0")/.." || exit; : "${W:?}"; export W
${RUN:+$RUN 2 4 --} scripts/build-guest.sh tools && gcc -O2 -w -o "$W/bin/host" src/host.c -lavcodec -lavutil -lswscale -lm -lpthread || exit
both() { local b=$1 c=$2 out=$3; shift 3; ${RUN:+$RUN $b $c --} bash -c 'o=$1; shift; s=$1; shift; for k in fc ch; do "$s" $k "$@" >"results/$o.$k.log" 2>&1 & done; wait' _ "$out" "$@"; }
both 4 6 sound scripts/sound.sh 15 3
both 6 6 a11y scripts/a11y.sh 3
both 3 4 actors scripts/actors.sh 3 xvfb
for k in fc ch; do for s in xvfb sway; do ${RUN:+$RUN 8 8 --} scripts/restore.sh $k $s 3 1 4 8 >"results/restore-$s.$k.log" 2>&1; done; done
# Again on a quiet machine: the transport and the X11 screen.
${RUN:+$RUN 3 6 --} scripts/transport.sh; for k in fc ch; do grep -v '^BAD' "$W/transport.$k" >"results/transport-quiet.$k.log"; done
CODECS="h264" both 5 9 screen-quiet scripts/screen.sh 15 3 xvfb xorg sway
sed -i "s#$W#\$W#g" results/*.log
