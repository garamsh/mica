# Sourced by the measurement scripts. W is the scratch directory (see README.md); VMs run as the user.
: "${W:?}"; H=${H:-$W/bin/host}
api() { local n=$1 m=$2 p=$3 d=${4:-}; curl -sS --unix-socket "$W/run/$n/api" -X "$m" -H 'Content-Type: application/json' ${d:+-d "$d"} "http://x$p"; }
# vm_start <name> fc|ch <MiB> <cpus> [shared file for virtio-pmem] : boots and waits for its shell.
vm_start() { local n=$1 k=$2 mem=$3 cpu=$4 pm=${5:-} d=$W/run/$1; rm -rf "$d"; mkdir -p "$d"; cd "$d" || return
  local args="console=ttyS0 reboot=k panic=1 root=/dev/vda ro init=/init quiet i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd"
  if [ "$k" = fc ]; then
    local pj=""; [ -n "$pm" ] && pj=",\"pmem\":[{\"id\":\"pm0\",\"path_on_host\":\"$pm\",\"root_device\":false,\"read_only\":false}]"
    cat >cfg.json <<J
{"boot-source":{"kernel_image_path":"$W/kobj/vmlinux","boot_args":"$args"},"machine-config":{"vcpu_count":$cpu,"mem_size_mib":$mem},
"drives":[{"drive_id":"root","path_on_host":"$W/rootfs.ext4","is_root_device":false,"is_read_only":true},{"drive_id":"tools","path_on_host":"${TOOLS:-$W/tools.ext4}","is_root_device":false,"is_read_only":true}],
"vsock":{"guest_cid":3,"uds_path":"$d/vsock"}$pj}
J
    "$W/fc/firecracker" --api-sock "$d/api" --enable-pci --config-file cfg.json >console.log 2>&1 &
  else
    "$W/bin/ch" --api-socket "$d/api" --kernel "$W/kobj/vmlinux" --cmdline "$args" --cpus "boot=$cpu" --memory "size=${mem}M${CH_MEM:-}" --serial tty --console off \
      --disk "path=$W/rootfs.ext4,readonly=on,image_type=raw" "path=${TOOLS:-$W/tools.ext4},readonly=on,image_type=raw" --vsock "cid=3,socket=$d/vsock" ${pm:+--pmem "file=$pm"} ${CH_EXTRA:-} >console.log 2>&1 </dev/null &
  fi
  echo $! >"$d/pid"; "$H" "$d/vsock" wait; }
vm_stop() { kill "$(cat "$W/run/$1/pid")" 2>/dev/null; wait "$(cat "$W/run/$1/pid")" 2>/dev/null; }
g() { local n=$1; shift; timeout "${GT:-60}" "$H" "$W/run/$n/vsock" exec "export XDG_RUNTIME_DIR=/run/user/0 HOME=/root PATH=/usr/bin:/t; $*"; }
# Starts a long-running guest program in the background, its output in /tmp/<tag>.log.
bg() { local n=$1 t=$2; shift 2; g "$n" "setsid nohup $* >/tmp/$t.log 2>&1 </dev/null & disown"; }
h() { local n=$1; shift; "$H" "$W/run/$n/vsock" "$@"; }
cpu() { awk '{print ($14+$15)}' "/proc/$1/stat"; } # clock ticks of 10 ms
