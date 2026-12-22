# What make guest-kernel builds (docs/architecture/naru/image.md): the guest kernel the mica-guest
# package carries (ADR 0080), and the builder it starts from, whose config digest build.sh checks.
# build.sh runs this file in the pinned BuildKit of image/builder/builder.env, with the working
# directory image/pkgs, and sets the variables. Timestamps are rewritten to SOURCE_DATE_EPOCH and the
# builder's layers are not compressed, so two builds of one commit give one digest.

variable "SOURCE_DATE_EPOCH" {}
# The kernel's build timestamp, from image/build.env with SOURCE_DATE_EPOCH.
variable "KBUILD_BUILD_TIMESTAMP" {}
variable "OUT" {}

group "default" {
  targets = ["builder", "kernel-guest-naru"]
}

# The builder is the stage 0 of the kernel: the same Dockerfile run.sh builds, so build.sh can
# check its config digest against builder.env. Its output is discarded after that check.
target "builder" {
  context    = "../builder"
  dockerfile = "Dockerfile"
  args       = { SOURCE_DATE_EPOCH = SOURCE_DATE_EPOCH }
  output     = ["type=oci,dest=${OUT}/builder.tar,rewrite-timestamp=true,compression=uncompressed"]
}

# vmlinux and kernel.config, the kernel's .config, written to OUT/kernel-guest-naru.
target "kernel-guest-naru" {
  context    = "kernel"
  dockerfile = "Dockerfile"
  contexts = {
    builder = "target:builder"
    lib     = "."
  }
  args   = { SOURCE_DATE_EPOCH = SOURCE_DATE_EPOCH, KBUILD_BUILD_TIMESTAMP = KBUILD_BUILD_TIMESTAMP }
  output = ["type=local,dest=${OUT}/kernel-guest-naru"]
}
