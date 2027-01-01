#!/bin/sh
# pod.sh <name> [shared|writable|part|attribute]: a Pod of a restricted namespace with three
# containers, two of them with a door. The second word makes one the driver is to refuse.
ro=true sub='' more='' three=''
case "${2:-}" in
  shared) three='volumeMounts: [{name: two, mountPath: /run/sandbox/gateway}]' ;;
  writable) ro=false ;;
  part) sub=', subPath: gateway.sock' ;;
  attribute) more=', container: two' ;;
esac
c() { cat <<Y
    - name: $1
      image: spike.garam.sh/spike:1
      imagePullPolicy: Never
      args: [wait]
      securityContext: {runAsUser: $2, allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
      $3
Y
}
cat <<Y
apiVersion: v1
kind: Pod
metadata: {name: $1, namespace: bodies}
spec:
  hostUsers: false
  terminationGracePeriodSeconds: 1
  securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, seccompProfile: {type: RuntimeDefault}}
  volumes:
    - {name: one, csi: {driver: gateway-socket.spike.garam.sh, readOnly: $ro, volumeAttributes: {egressPolicy: policy-one$more}}}
    - {name: two, csi: {driver: gateway-socket.spike.garam.sh, readOnly: true, volumeAttributes: {egressPolicy: policy-two}}}
  containers:
Y
c one 65533 "volumeMounts: [{name: one, mountPath: /run/sandbox/gateway$sub}]"
c two 65534 'volumeMounts: [{name: two, mountPath: /run/sandbox/gateway}]'
c none 65535 "$three"
