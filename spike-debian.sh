# runs in debian:12 as root, with the Feature at /feature and the test's X program at /x-window
set -u
export DEBIAN_FRONTEND=noninteractive
cp -R /feature /tmp/feature
bash /tmp/feature/install.sh >/tmp/install.log 2>&1; tail -2 /tmp/install.log
apt-get install -y -qq strace procps >/dev/null 2>&1
export DISPLAY=:0
busy() { cat /proc/[0-9]*/stat 2>/dev/null | awk '/sway|mica-device/ {n=split($0,a,") "); split(a[n],b," "); print a[1], b[12]+b[13]}'; }
round() {
  strace -f -qq -s 200 -e trace=execve,exit_group,kill,unlink,openat,connect -o /tmp/trace.$1 mica-wayland-screen >/tmp/sway.$1 2>&1 &
  sleep 3
  busy; sleep 10; busy
  echo "== x-window $1"
  timeout 5 setpriv --reuid 65534 --regid 65534 --clear-groups /x-window; echo "rc $?"
  cat /tmp/sway.$1
  grep -nE "Xwayland|xkbcomp|exited|killed" /tmp/trace.$1 | tail -30
}
round 1
kill -9 $(pidof sway); sleep 1
round 2
tail -60 /tmp/trace.2
