# The figures of docs/architecture/evidence/wayland.md: cargo build --release, docker build -t wayland . and docker run --rm wayland
export XDG_RUNTIME_DIR=/run/u WLR_BACKENDS=headless WLR_RENDERER=pixman WLR_LIBINPUT_NO_DEVICES=1
dpkg-query -W -f '${Package} ${Version}\n' sway labwc cage weston 'libwlroots*' xvfb 2>/dev/null

look() {
  name=$1; shift
  "$@" >"/tmp/$name.log" 2>&1 & server=$!; sleep 1.5
  display=$(ls /run/u | grep -E '^wayland-[0-9]+$' | head -1)
  echo "== $name"
  WAYLAND_DISPLAY=$display wayland-info 2>&1 | grep -oE "interface: '[a-z_0-9]+',\s+version:\s+[0-9]+" | grep -E 'screencopy|virtual|wlr_output_manager|image_copy'
  grep -E '^(Rss|Pss):' /proc/$server/smaps_rollup
  kill $server; sleep 0.7
}
printf 'xwayland enable\noutput HEADLESS-1 mode --custom 1280x800@60Hz\n' >/home/u/config
look sway sway -c /home/u/config
look labwc labwc
look cage cage sleep 60
look weston weston --backend=headless-backend.so --width=1280 --height=800 --socket=wayland-5
Xvfb :7 -screen 0 1280x800x24 >/dev/null 2>&1 & x=$!; sleep 1
echo "== Xvfb"; grep -E '^(Rss|Pss):' /proc/$x/smaps_rollup; kill $x

sway -c /home/u/config >/tmp/sway.log 2>&1 & server=$!; sleep 1.5
export WAYLAND_DISPLAY=wayland-1
for rate in 60 120 240; do
  echo "== from a click to its picture at $rate Hz"
  wlr-randr --output HEADLESS-1 --custom-mode "1280x800@$rate"
  QUIET=1 /probe app >/dev/null 2>&1 & app=$!; sleep 0.7
  timeout 15 /probe drive latency; kill $app; sleep 0.2
done
echo "== what is left of a pointer and a keyboard that ended with something down"
/probe app >/tmp/app.log 2>&1 & app=$!; sleep 0.5
for what in press-die let-go keys keys; do echo "-- $what" >>/tmp/app.log; /probe drive $what; sleep 0.3; done
kill $app; grep -E '^--| Key | Button |keymap|keys:' /tmp/app.log | cut -c1-220
kill $server
