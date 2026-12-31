# runs in debian:12 as root
set -u
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq; apt-get install -y -qq --no-install-recommends sway xwayland xvfb openbox gdb procps x11-xkb-utils >/dev/null 2>&1
ulimit -c unlimited; sysctl -w kernel.core_pattern=/tmp/core.%e.%p
mkdir -p /h; chmod 777 /h
setpriv --reuid 65534 --regid 65534 --clear-groups env HOME=/h MICA_DEVICE_DRIVER=/driver /devices.test -test.v -test.skip '/x11$|/./x11$|/././x11$' -test.run '^(TestTheDriversPassTheSuite|TestNothingStays|TestAMonitor|TestADriverThat|TestAProgram|TestAKey|TestAStop|TestAFrame|TestTheMonitorGoes)' >/tmp/log 2>&1; echo "rc $?"
grep -E '^ *--- ' /tmp/log; grep -vE '^ *(---|===)' /tmp/log | cut -c1-300 | head -150
for c in /tmp/core.*; do [ -f "$c" ] || continue; echo "== $c"; gdb -batch -ex bt "$(command -v "$(echo "$c" | cut -d. -f2)")" "$c" 2>&1 | tail -30; done
