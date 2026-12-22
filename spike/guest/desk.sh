#!/bin/bash
# Starts one screen stack in the guest. Usage: desk.sh xvfb|xorg|sway <app args...>
# xvfb: today's plugin stack. xorg: Xorg with the dummy driver, which reads evdev. sway, sway240: wlroots headless at 60 or 240 Hz.
s=$1; shift; export XDG_RUNTIME_DIR=/run/user/0 HOME=/root PATH=/usr/bin:/t
r() { t=$1; shift; setsid nohup "$@" >/tmp/$t.log 2>&1 </dev/null & }
wx() { for i in $(seq 100); do [ -S /tmp/.X11-unix/X1 ] && return; sleep .1; done; }
case $s in
xvfb) r x Xvfb :1 -screen 0 1920x1080x24 -nolisten tcp -ac; wx; export DISPLAY=:1; r wm openbox; sleep .5; r vnc x11vnc -display :1 -localhost -noipv6 -rfbport 5900 -forever -shared -nopw -quiet
  r vncv socat VSOCK-LISTEN:5900,fork,reuseaddr TCP:127.0.0.1:5900; r input /t/inputd xtest $ARB;;
xorg) mkdir -p /run/udev; /usr/lib/systemd/systemd-udevd --daemon; r input /t/inputd uinput $ARB; sleep .5; udevadm trigger; udevadm settle; r x Xorg :1 -config /t/xorg.conf -nolisten tcp -ac -noreset -novtswitch -sharevts -logfile /tmp/xorg.log; wx; export DISPLAY=:1; r wm openbox; sleep .5;;
sway|sway240) sed "s/@60Hz/@${s#sway}Hz/; s/@Hz/@60Hz/" /t/sway.conf >/tmp/sway.conf; export WLR_BACKENDS=headless WLR_RENDERER=pixman WLR_LIBINPUT_NO_DEVICES=1 WLR_HEADLESS_OUTPUTS=1; r x sway -c /tmp/sway.conf; for i in $(seq 100); do [ -S /run/user/0/wayland-1 ] && break; sleep .1; done; sleep .5; export WAYLAND_DISPLAY=wayland-1; r input /t/inputd wlr $ARB;;
esac
sleep .3; if [[ $s = sway* ]]; then r app /t/wlapp "$@"; sleep .5; r cap env ${CAPENV:-A=1} /t/wlcap $CAPARG; else r app /t/xapp "$@"; sleep .3; r cap env ${CAPENV:-A=1} /t/xcap $CAPARG; fi; sleep .7
