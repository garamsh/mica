#!/bin/bash
# Compiles the guest programs against the guest's own libraries (bwrap, no container) and makes the
# two disks. Usage: W=<scratch> build-guest.sh [root|tools]
set -e; here=$(cd "$(dirname "$0")/.." && pwd); : "${W:?}"
if [ "${1:-root}" = root ]; then
  mkdir -p "$W/sysroot"; tar -C "$W/sysroot" --no-same-owner --exclude='dev/*' -xf "$W/rootfs.tar" 2>/dev/null || true
  rm -f "$W/rootfs.ext4"; truncate -s 4G "$W/rootfs.ext4"; mkfs.ext4 -q -F -O ^has_journal -d "$W/rootfs.tar" "$W/rootfs.ext4"
  debugfs -w -R "write $here/guest/init init" "$W/rootfs.ext4" 2>/dev/null; debugfs -w -R "set_inode_field init mode 0100755" "$W/rootfs.ext4" 2>/dev/null; debugfs -w -R "mkdir t" "$W/rootfs.ext4" 2>/dev/null
fi
mkdir -p "$W/t"; cp "$here"/guest/*.sh "$here"/guest/*.py "$here"/guest/*.conf "$here"/guest/*.html "$W/t/" 2>/dev/null || true; [ -f "$W/page.html" ] && cat "$W/page.html" "$here/guest/a11y.html" >"$W/t/page.html"
cat >"$W/t/build.sh" <<'B'
set -e; cd /src; o=/t; X=/tmp/p; mkdir -p $X; C="gcc -O2 -w -I$X"
for p in stable/xdg-shell/xdg-shell staging/ext-image-copy-capture/ext-image-copy-capture-v1 staging/ext-image-capture-source/ext-image-capture-source-v1 staging/ext-foreign-toplevel-list/ext-foreign-toplevel-list-v1; do n=$(basename $p); f=/usr/share/wayland-protocols/$p.xml; wayland-scanner client-header $f $X/$n.h; wayland-scanner private-code $f $X/$n.c; done
f=/usr/share/wlr-protocols/unstable/wlr-virtual-pointer-unstable-v1.xml; wayland-scanner client-header $f $X/wlr-virtual-pointer-unstable-v1.h; wayland-scanner private-code $f $X/vp.c
AV="-lavcodec -lavutil -lswscale"; E="$X/ext-image-copy-capture-v1.c $X/ext-image-capture-source-v1.c $X/ext-foreign-toplevel-list-v1.c"
$C -o $o/gtool gtool.c shm.c -lm -lpthread & $C -o $o/xapp xapp.c -lX11 -lm & $C -o $o/xcap xcap.c shm.c -lX11 -lXext -lXdamage -lXfixes $AV -lm &
$C -o $o/wlapp wlapp.c $X/xdg-shell.c -lwayland-client -lm & $C -o $o/wlcap wlcap.c shm.c $E -lwayland-client $AV -lm & $C -o $o/inputd inputd.c $X/vp.c -lX11 -lXtst -lwayland-client -lm -lpthread &
$C -o $o/audio audio.c $(pkg-config --cflags --libs libpipewire-0.3) -lm -lpthread & wait; for b in gtool xapp xcap wlapp wlcap inputd audio; do [ -x $o/$b ] || { echo "no $b"; exit 1; }; done
B
bwrap --bind "$W/sysroot" / --dev /dev --proc /proc --tmpfs /tmp --bind "$W/t" /t --ro-bind "$here/src" /src bash /t/build.sh
rm -f "$W/tools.ext4"; truncate -s 64M "$W/tools.ext4"; mkfs.ext4 -q -F -O ^has_journal -d "$W/t" "$W/tools.ext4"; echo built
