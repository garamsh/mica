#!/bin/sh
# thief.sh <name> <claim>: a Pod that names another Pod's claim.
cat <<Y
apiVersion: v1
kind: Pod
metadata: {name: $1, namespace: bodies}
spec:
  hostUsers: false
  terminationGracePeriodSeconds: 1
  securityContext: {runAsNonRoot: true, runAsUser: 65533, seccompProfile: {type: RuntimeDefault}}
  resourceClaims: [{name: one, resourceClaimName: $2}]
  containers:
    - name: thief
      image: spike.garam.sh/spike:1
      imagePullPolicy: Never
      args: [wait]
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
      resources: {claims: [{name: one}]}
Y
