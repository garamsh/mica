#!/bin/bash
# run.sh <part>: the checks of one part (away, thief, reboot), on a cluster of one node that k3s made. Prints one line for each.
set -u
part=$1
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
cd "$(dirname "$0")"
k() { kubectl "$@"; }
why() { k describe pods -n bodies | tail -50; k get resourceclaims -A -o wide; k logs -n spike-driver ds/driver | tail -30
  journalctl -u k3s --no-pager | grep -i "cdi\|dra\|createcontainer\|runc" | tail -15 | cut -c1-900; exit 1; }
in_() { k exec -n bodies "$1" -c "$2" -- /spike "${3:-once}" 2>&1; }
# is <what> <want> <command...>: tries for 40 s, or as many times 2 s as TRIES says, and ends the run with what the cluster says of it.
is() { local what=$1 want=$2 got at=$SECONDS; shift 2
  for _ in $(seq ${TRIES:-20}); do got=$("$@" 2>&1); [[ $got == $want ]] && { echo "ok   $what: $got (after $((SECONDS-at)) s)"; return; }; sleep 2; done
  echo "FAIL $what: want $want, got $got"; why; }
restarts() { k get pod -n bodies "$1" -o jsonpath='{.status.containerStatuses[*].restartCount}'; }
phase() { k get pod -n bodies "$1" -o jsonpath='{.status.phase}'; }
claim() { k get pod -n bodies "$1" -o jsonpath='{.status.resourceClaimStatuses[?(@.name=="one")].resourceClaimName}'; }

k apply -f cluster.yaml
k rollout status -n spike-driver ds/driver --timeout=120s
is "the node's slice" "8" sh -c "kubectl get resourceslices -o jsonpath='{.items[0].spec.devices[*].name}' | wc -w"
./pod.sh a | k apply -f -
k wait -n bodies pod/a --for=condition=Ready --timeout=60s || why
is "container one" "policy-one" in_ a one
is "container two" "policy-two" in_ a two
is "container none" "none" in_ a none
is "a write into the door" "*read-only*" in_ a one write

if [ $part = away ]; then
echo "== the driver away and back"
k delete -n spike-driver ds/driver --cascade=foreground
is "one while nobody listens" "closed*" in_ a one
./pod.sh late | k apply -f -
sleep 20; is "a new Pod waits" "Pending" phase late
k apply -f cluster.yaml >/dev/null; k rollout status -n spike-driver ds/driver --timeout=120s
is "one again, the same container" "policy-one" in_ a one
is "no container started again" "0 0 0" restarts a
TRIES=100 is "the Pod that waited" "policy-one" in_ late one
k delete -n bodies pod/late

echo "== a container started again"
crictl() { k3s crictl "$@"; }
crictl stop "$(crictl ps --name '^one$' -q | head -1)"
is "one started again" "*1*" restarts a
is "one after it" "policy-one" in_ a one

fi; if [ $part = thief ]; then
echo "== another Pod names the claim"
./thief.sh thief "$(claim a)" | k apply -f -
is "without the policy" "policy-one" in_ thief thief
k delete -n bodies pod/thief
k apply -f policy.yaml; sleep 10
./thief.sh thief2 "$(claim a)" | k apply -f -
sleep 30; is "with it, the Pod" "Pending" phase thief2
k get events -n bodies --field-selector involvedObject.name=thief2 -o custom-columns=R:.reason,M:.message
./pod.sh b | k apply -f -
is "an own Pod with the policy" "policy-one" in_ b one
k delete -n bodies pod/thief2 pod/b

fi; if [ $part = reboot ]; then
echo "== k3s started again"
systemctl restart k3s; sleep 10; k wait --for=condition=Ready node --all --timeout=120s
is "one after the kubelet" "policy-one" in_ a one

echo "== as after a reboot: every container ended, /run emptied of ours"
k3s-killall.sh >/dev/null 2>&1; rm -rf /run/spike /var/run/cdi
systemctl start k3s; sleep 15; k wait --for=condition=Ready node --all --timeout=180s
TRIES=100 is "one after it" "policy-one" in_ a one
is "two after it" "policy-two" in_ a two

fi
echo "== the Pod deleted"
k delete -n bodies pod/a
is "doors left" "0" sh -c 'ls /run/spike/doors | wc -l'
is "devices left" "0" sh -c 'ls /var/run/cdi | wc -l'
echo; k logs -n spike-driver ds/driver | tail -40
k version; containerd_v=$(k get node -o jsonpath='{.items[0].status.nodeInfo.containerRuntimeVersion} {.items[0].status.nodeInfo.kernelVersion}'); echo "$containerd_v"
