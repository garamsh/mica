#!/bin/bash
# Runs in a D-Bus session: turns accessibility on, starts Chrome on the page, and runs the measurement.
# Usage: session.sh <hash> <measurement> [chrome flag...]
hash=$1 what=$2; shift 2
gdbus call --session --dest org.a11y.Bus --object-path /org/a11y/bus --method org.freedesktop.DBus.Properties.Set org.a11y.Status IsEnabled '<true>'
[ -z "$READER" ] || gdbus call --session --dest org.a11y.Bus --object-path /org/a11y/bus --method org.freedesktop.DBus.Properties.Set org.a11y.Status ScreenReaderEnabled '<true>'
data=$(mktemp -d)
google-chrome --no-first-run --no-default-browser-check --disable-gpu --user-data-dir="$data" "$@" "file://$PWD/page.html$hash" >chrome.log 2>&1 &
chrome=$!
sleep 8
$what
echo "memory of chrome: $(for p in $(pgrep -f "$data"); do sudo sed -n 's/^Pss: *\([0-9]*\) kB/\1/p' /proc/$p/smaps_rollup; done | paste -sd+ | bc) KiB"
kill $chrome; sleep 1
