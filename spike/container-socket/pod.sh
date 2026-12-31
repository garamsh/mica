#!/bin/sh
# pod.sh <name>: a Pod of a restricted namespace with three containers, two of them with a door.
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
  resourceClaims: [{name: one, resourceClaimTemplateName: one}, {name: two, resourceClaimTemplateName: two}]
  containers:
Y
c one 65533 'resources: {claims: [{name: one}]}'
c two 65534 'resources: {claims: [{name: two}]}'
c none 65535 ''
