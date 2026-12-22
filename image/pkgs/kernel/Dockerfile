# The guest kernel: tinyconfig with guest-naru/naru.config merged. olddefconfig then resolves the
# result, and the build fails unless the final .config has a line matching each line of
# guest-naru/required.txt, so an option that a dependency turned off is not left out of the kernel
# unseen. The last stage holds what the build writes: vmlinux and kernel.config.
FROM builder AS source
SHELL ["/bin/bash", "-euo", "pipefail", "-c"]
ARG SOURCE_DATE_EPOCH
ARG KBUILD_BUILD_TIMESTAMP
ENV TZ=UTC LC_ALL=C SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH} \
    KBUILD_BUILD_TIMESTAMP=${KBUILD_BUILD_TIMESTAMP} KBUILD_BUILD_USER=naru \
    KBUILD_BUILD_HOST=naru KBUILD_BUILD_VERSION=1
COPY --from=lib fetch.sh /usr/local/bin/fetch.sh
COPY pin.env /pin.env
WORKDIR /build
RUN . /pin.env && fetch.sh "$KERNEL_URL" "$KERNEL_SHA256" linux.tar.xz \
 && tar -xf linux.tar.xz && mv "linux-$KERNEL_VERSION" linux && rm linux.tar.xz

FROM source AS built
COPY guest-naru/ /kernel/
RUN mkdir obj \
 && make -C linux O=/build/obj ARCH=x86_64 tinyconfig >/dev/null \
 && (cd linux && scripts/kconfig/merge_config.sh -m -O /build/obj /build/obj/.config /kernel/naru.config >/dev/null) \
 && make -C linux O=/build/obj ARCH=x86_64 olddefconfig >/dev/null \
 && missing=0 \
 && while IFS= read -r line; do \
      case "$line" in '' | '##'*) continue ;; esac; \
      if ! grep -Eqx -e "$line" /build/obj/.config; then \
        echo "kernel: the final .config has no line matching: $line" >&2; missing=$((missing + 1)); \
      fi; \
    done </kernel/required.txt \
 && if [ "$missing" -ne 0 ]; then echo "kernel: $missing required option(s) missing from the final .config" >&2; exit 1; fi \
 && echo "kernel: the final .config meets all $(grep -vc -e '^##' -e '^$' /kernel/required.txt) lines of required.txt"
RUN make -C linux O=/build/obj ARCH=x86_64 -j"$(nproc)" vmlinux >build.log 2>&1 \
    || { tail -n 40 build.log >&2; echo "kernel: the build failed" >&2; exit 1; } \
 && mkdir /out && install -m 0644 obj/.config /out/kernel.config && install -m 0644 obj/vmlinux /out/vmlinux

FROM scratch
COPY --from=built /out /
