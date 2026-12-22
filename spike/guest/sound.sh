#!/bin/bash
# PipeWire with a virtual speaker at a fixed quantum. Usage: sound.sh <frames a period>
export XDG_RUNTIME_DIR=/run/user/0 HOME=/root PATH=/usr/bin:/t; q=$1
pkill -x audio; pkill -x wireplumber; pkill -x pipewire; sleep .5; mkdir -p /etc/pipewire/pipewire.conf.d
cat > /etc/pipewire/pipewire.conf.d/spike.conf <<C
context.properties = { default.clock.rate = 48000 default.clock.quantum = $q default.clock.min-quantum = $q default.clock.max-quantum = $q }
context.objects = [ { factory = adapter args = { factory.name = support.null-audio-sink node.name = spike-speaker media.class = Audio/Sink audio.position = [ MONO ] monitor.channel-volumes = true } } ]
C
r() { t=$1; shift; setsid nohup "$@" >/tmp/$t.log 2>&1 </dev/null & }
r pw pipewire; sleep .5; r wp dbus-run-session wireplumber; sleep 2
r tone /t/audio tone $q; r cap /t/audio cap $q; r mic /t/audio mic $q; sleep 1; PIPEWIRE_NODE=mic r rec /t/audio rec $q; sleep 1; pw-link -l | head -20
