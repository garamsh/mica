#!/bin/bash
# run.sh: every check, on a cluster of one node that k3s made. Prints one line for each and goes on
# after one that fails, so that one run says all.
set -u
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
cd "$(dirname "$0")"
k() { kubectl "$@"; }
bad=0
why() { k describe pods -n bodies | tail -40; k logs -n spike-driver ds/driver -c driver --tail=20; k logs -n spike-driver ds/driver -c registrar --tail=5
  journalctl -u k3s --no-pager | grep -i "gateway-socket" | tail -8 | cut -c1-700; }
# is <what> <want> <command...>: tries for 40 s, or as many times 2 s as TRIES says.
is() { local what=$1 want=$2 got at=$SECONDS; shift 2
  for _ in $(seq ${TRIES:-20}); do got=$("$@" 2>&1); [[ $got == $want ]] && { echo "ok   $what: $got (after $((SECONDS-at)) s)"; return; }; sleep 2; done
  echo "FAIL $what: want $want, got $got"; bad=1; why; }
in_() { timeout 10 kubectl exec -n bodies "$1" -c "$2" -- /spike "${3:-once}" 2>&1; }
get() { k get pod -n bodies "$1" -o jsonpath="$2"; }
uid() { get "$1" '{.metadata.uid}'; }
restarts() { get "$1" '{.status.containerStatuses[*].restartCount}'; }
events() { k get events -n bodies --field-selector "involvedObject.name=$1,reason=FailedMount" -o jsonpath='{.items[*].message}'; }
mounts() { grep -c 'kubernetes.io~csi/.*/mount ' /proc/self/mountinfo; }
count() { find "$1" -mindepth 1 -maxdepth 1 2>/dev/null | wc -l; }
up() { k apply -f cluster.yaml >/dev/null; k rollout status -n spike-driver ds/driver --timeout=120s; }
none_left() { is "doors left" 0 count /run/spike/doors; is "mounts left" 0 mounts
  is "records left" 0 count /var/lib/kubelet/plugins/gateway-socket.spike.garam.sh/doors; }

up || why
is "the driver on the node" "*gateway-socket.spike.garam.sh*" k get csinodes -o jsonpath='{.items[*].spec.drivers[*].name}'
./pod.sh a | k apply -f -
k wait -n bodies pod/a --for=condition=Ready --timeout=90s || why
A=$(uid a)
is "container one" "policy-one $A one" in_ a one
is "container two" "policy-two $A two" in_ a two
is "container none" "none" in_ a none
is "a write into the door" "*read-only*" in_ a one write

echo "== volumes the driver is to refuse"
for how in shared writable part attribute; do ./pod.sh "$how" "$how" | k apply -f - >/dev/null; done
is "two containers, one volume" "*mounted more than once*" events shared
is "a volume not read-only" "*not read-only*" events writable
is "a part of the volume" "*by a part of it*" events part
is "an attribute of the Pod's own" "*has the attribute*" events attribute
for how in shared writable part attribute; do is "no container of it runs" "Pending" get $how '{.status.phase}'; done
k delete -n bodies pod/shared pod/writable pod/part pod/attribute

echo "== the same name again, another Pod"
./pod.sh b | k apply -f -; k wait -n bodies pod/b --for=condition=Ready --timeout=60s; B=$(uid b)
k delete -n bodies pod/b; ./pod.sh b | k apply -f -; k wait -n bodies pod/b --for=condition=Ready --timeout=60s
is "another box" "policy-one $(uid b) one" in_ b one
[ "$B" != "$(uid b)" ] && echo "ok   its uid was $B"
k delete -n bodies pod/b

echo "== an ephemeral container that mounts the volume of one"
k patch pod -n bodies a --subresource=ephemeralcontainers -p '{"spec":{"ephemeralContainers":[{"name":"debug","image":"spike.garam.sh/spike:1","imagePullPolicy":"Never","args":["wait"],"securityContext":{"runAsUser":65535,"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}},"volumeMounts":[{"name":"one","mountPath":"/run/sandbox/gateway"}]}]}}'
is "what it gets" "policy-one $A one" in_ a debug

echo "== the driver away and back"
k delete -n spike-driver ds/driver --cascade=foreground
is "one while nobody listens" "closed*" in_ a one
./pod.sh late | k apply -f -
sleep 15; is "a new Pod waits" "Pending" get late '{.status.phase}'
up
is "one again, the same container" "policy-one $A one" in_ a one
is "no container started again" "0 0 0" restarts a
TRIES=100 is "the Pod that waited" "policy-one * one" in_ late one
is "mounts, one for each door" 4 mounts

echo "== a container started again"
k3s crictl stop "$(k3s crictl ps --name '^two$' --label io.kubernetes.pod.uid="$A" -q)"
is "two started again" "*1*" restarts a
is "two after it" "policy-two $A two" in_ a two

echo "== a Pod forced away while the driver is"
k delete -n spike-driver ds/driver --cascade=foreground
k delete -n bodies pod/late --force --grace-period=0
sleep 5; echo "mounts while the driver is away: $(mounts)"
systemctl restart k3s; sleep 10; k wait --for=condition=Ready node --all --timeout=120s
echo "mounts after the kubelet started again: $(mounts)"
up
TRIES=100 is "mounts, those of a alone" 2 mounts
is "doors, those of a alone" 2 count /run/spike/doors

echo "== k3s started again with the driver there"
systemctl restart k3s; sleep 10; k wait --for=condition=Ready node --all --timeout=120s
is "one after the kubelet" "policy-one $A one" in_ a one
sleep 20; is "no mount over another" 2 mounts

echo "== as after a reboot: every container ended, no mount, /run emptied of ours"
k3s-killall.sh >/dev/null 2>&1; rm -rf /run/spike; echo "mounts: $(mounts)"
systemctl start k3s; sleep 15; k wait --for=condition=Ready node --all --timeout=180s
TRIES=100 is "one after it" "policy-one $A one" in_ a one
is "two after it" "policy-two $A two" in_ a two

echo "== the Pod deleted"
k delete -n bodies pod/a
none_left
echo; k logs -n spike-driver ds/driver -c driver --tail=40
k version; k get node -o jsonpath='{.items[0].status.nodeInfo.containerRuntimeVersion} {.items[0].status.nodeInfo.kernelVersion}'
exit $bad
