#!/bin/bash
# Question 7: suspend, wake and copy with the screen driver on. Each copy runs in bwrap, which binds its own
# directory and its own shared-memory file at the paths the snapshot recorded (as mica's fixed paths do).
# Usage: restore.sh fc|ch <xvfb|sway> <rounds> <counts...>
. "$(dirname "$0")/lib.sh"; k=$1 st=$2 R=$3; shift 3; n=f$k f=/dev/shm/drv-f$k; export SHM_OFF=2097152 SHM_LEN=67108864; MEM=${MEM:-512}
truncate -s 96M "$f"; vm_start "$n" "$k" "$MEM" 2 "$f"; d=$W/run/$n; snap=$d/snap; mkdir -p "$snap"
g "$n" "ndctl create-namespace -f -e namespace0.0 -m devdax -M mem -a 2M >/dev/null; cat /proc/sys/kernel/random/uuid | tr -d - >/etc/machine-id; CAPENV='SHM_DEV=/dev/dax0.0 SHM_LEN=67108864' /t/desk.sh $st -period ${PERIOD:-33}"
timeout 6 "$H" "$d/vsock" view 3 "$f" | head -1
ID='echo "id host=$(cat /proc/sys/kernel/hostname) machine=$(cat /etc/machine-id | cut -c1-8) boot=$(cut -c1-8 /proc/sys/kernel/random/boot_id) random=$(od -An -N6 -tx1 /dev/urandom | tr -d " ") wall-behind-ms=$(( ('"NOW"' - $(date +%s%N)) / 1000000 )) uptime=$(cut -d" " -f1 /proc/uptime)"'
ident() { "$H" "$1" exec "${ID/NOW/$(date +%s%N)}"; }
ident "$d/vsock"
t=$(date +%s%N)
if [ "$k" = fc ]; then api "$n" PATCH /vm '{"state":"Paused"}'; api "$n" PUT /snapshot/create "{\"snapshot_type\":\"Full\",\"snapshot_path\":\"$snap/state\",\"mem_file_path\":\"$snap/mem\"}"
else api "$n" PUT /api/v1/vm.pause; api "$n" PUT /api/v1/vm.snapshot "{\"destination_url\":\"file://$snap\"}"; fi
echo "suspend: pause and snapshot $(( ($(date +%s%N) - t) / 1000000 )) ms, $(du -sm "$snap" | cut -f1) MiB on disk"
vm_stop "$n"; rm -f "$d/vsock" "$d/api"
copy() { local i=$1 mode=$2 c=$W/run/c$k$1 cf=/dev/shm/drv-c$k$1; rm -rf "$c"; mkdir -p "$c/snap"; rm -f "$cf"; truncate -s 96M "$cf"; ln "$snap"/* "$c/snap/"
  local b=(bwrap --dev-bind / / --bind "$c" "$d" --bind "$cf" "$f"); export VMM_LOG=$c/vmm.log
  if [ "$k" = fc ]; then API_SOCK=$c/api API_BODY="{\"snapshot_path\":\"$snap/state\",\"mem_backend\":{\"backend_type\":\"File\",\"backend_path\":\"$snap/mem\"},\"resume_vm\":true}" "$H" "$c/vsock" first "$cf" "${b[@]}" "$W/fc/firecracker" --api-sock "$d/api" --enable-pci
  else "$H" "$c/vsock" first "$cf" "${b[@]}" "$W/bin/ch" --api-socket "$d/api" --restore "source_url=file://$snap,resume=true,memory_restore_mode=$mode"; fi; }
modes=${MODES:-$([ "$k" = fc ] && echo file || echo "copy copyonwrite")}
for r in $(seq "$R"); do for m in $modes; do for c in "$@"; do echo "# $k $st $m copies=$c round $r load $(cut -d' ' -f1 /proc/loadavg)"
  for i in $(seq "$c"); do copy "$i" "$m" & p[i]=$!; done; for i in $(seq "$c"); do wait "${p[i]}"; done
  [ "$r" = 1 ] && for i in $(seq "$c"); do ident "$W/run/c$k$i/vsock"; done
  echo "vmm PSS total $(for q in $(pgrep -f "[a]pi-sock.* $d/api"); do awk '/^Pss:/{print $2}' "/proc/$q/smaps_rollup" 2>/dev/null; done | awk '{s+=$1} END{print int(s/1024)}') MiB"
  pkill -f "[a]pi-sock.* $d/api"; sleep .7; rm -f /dev/shm/drv-c$k*
done; done; done; rm -rf "$W"/run/c"$k"[0-9]* "$snap"; rm -f "$f"
