#!/bin/bash
# Starts an accessibility bus of its own and a browser on the page, and runs the measurement.
# Usage: session.sh <hash> <measurement> <browser command...>
hash=$1 what=$2; shift 2
dir=$(mktemp -d); export AT_SPI_BUS_ADDRESS=unix:path=$dir/bus
grep -v servicedir /usr/share/defaults/at-spi2/accessibility.conf >"$dir/conf"
dbus-daemon --config-file="$dir/conf" --address="$AT_SPI_BUS_ADDRESS" --nofork & bus=$!
sleep 1; /usr/libexec/at-spi2-registryd & registry=$!
sleep 1; mkdir "$dir/data"
"${@//DATA/$dir/data}" "file://$PWD/page.html$hash" >browser.log 2>&1 & browser=$!
sleep 10
$what
echo "memory of the browser: $(for p in $(pgrep -f "$dir/data"); do sudo sed -n 's/^Pss: *\([0-9]*\) kB/\1/p' /proc/$p/smaps_rollup; done | paste -sd+ | bc) KiB"
kill $browser $registry $bus; sleep 1
