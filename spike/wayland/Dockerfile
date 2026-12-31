FROM ubuntu:24.04
RUN apt-get update && apt-get install -y --no-install-recommends sway labwc cage weston wlr-randr wayland-utils xvfb x11-xkb-utils xkb-data
RUN useradd -m u && install -d -o u -m 700 /run/u
COPY run.sh /run.sh
COPY target/release/probe /probe
USER u
CMD ["bash", "/run.sh"]
