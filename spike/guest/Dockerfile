# The guest image of the driver spike: every candidate screen, input, sound and accessibility stack.
FROM archlinux:latest
RUN pacman -Syu --noconfirm --needed gcc pkgconf make wayland wayland-protocols wlr-protocols \
  sway wlroots0.20 seatd xorg-server xorg-server-xvfb xorg-xauth xf86-video-dummy xf86-input-libinput x11vnc openbox socat \
  pipewire pipewire-audio wireplumber at-spi2-core python python-gobject python-websockets chromium libei ffmpeg \
  libxtst libxdamage libxi libxkbcommon dbus ttf-dejavu ndctl iproute2 strace \
 && pacman -Scc --noconfirm
