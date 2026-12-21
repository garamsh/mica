{{/*
The labels every object of the chart carries. app.kubernetes.io/version is the release, which mvmctl
cluster upgrade-check reads (ADR 0188 item 6); a selector never uses it, since it changes at each upgrade.
*/}}
{{- define "mvmd.labels" -}}
app.kubernetes.io/part-of: mvmd
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{/* image renders an image of the chart's own: its repository and its tag, the chart's appVersion when empty. */}}
{{- define "mvmd.image" -}}
{{- printf "%s:%s" .image.repository (default .root.Chart.AppVersion .image.tag) -}}
{{- end -}}

{{/* runSocket is the runtime API socket of a handler's mvmd. */}}
{{- define "mvmd.runtimeSocket" -}}
{{- printf "/run/mvmd/%s/mvmd.sock" . -}}
{{- end -}}

{{/* The directory of the handlers' rendered mvmd configurations in the node agent's Pod. */}}
{{- define "mvmd.renderedConfigDir" -}}/run/mvmd-config{{- end -}}

{{/* The directory of the gateway's control socket on the node, shared by the gateway and the node agent. */}}
{{- define "mvmd.gatewayRunDir" -}}/run/sluice{{- end -}}

{{/* egressControl is "true" when the node agent sets the gateway's table. */}}
{{- define "mvmd.egressControl" -}}
{{- if and .Values.gateway.enabled .Values.gateway.listenAddress -}}true{{- end -}}
{{- end -}}

{{/*
mvmd.capabilities is the value of the annotation sandbox.garam.sh/capabilities on the RuntimeClass named
by the context's "class" (ADR 0194 item 6): runtimeClassCapabilities.<class> when the operator sets it,
empty for none, and otherwise what every node of the class serves. node-api and node-wake need the node
API, which is served once node.nodeAPI.tlsSecretName is set; egress needs the gateway's table set by the
node agent (mvmd.egressControl). grow-disk is never announced: the root disk does not grow.
*/}}
{{- define "mvmd.capabilities" -}}
{{- $root := .root -}}
{{- if hasKey $root.Values.runtimeClassCapabilities .class -}}
{{- index $root.Values.runtimeClassCapabilities .class -}}
{{- else -}}
{{- $caps := list -}}
{{- if $root.Values.node.nodeAPI.tlsSecretName -}}{{- $caps = concat $caps (list "node-api/v1" "node-wake/v1") -}}{{- end -}}
{{- $caps = concat $caps (list "suspend-memory/v1" "snapshot/v1" "template-restore/v1" "plugins/v1" "display/v1") -}}
{{- if include "mvmd.egressControl" $root -}}{{- $caps = append $caps "egress/v1" -}}{{- end -}}
{{- $caps = concat $caps (list "trust-policy/v1" "multi-container/v1") -}}
{{- join "," $caps -}}
{{- end -}}
{{- end -}}

{{/* The webhook's Service name, its namespace's DNS name and its serving Secret. */}}
{{- define "mvmd.webhookService" -}}mvm-controller{{- end -}}
{{- define "mvmd.webhookSecret" -}}mvm-controller-tls{{- end -}}

{{/*
mvmd.tokenBrokerCAWarning is the warning for a dns:/// tokenBroker.address without tokenBroker.ca, and
empty otherwise (checks.yaml, NOTES.txt).
*/}}
{{- define "mvmd.tokenBrokerCAWarning" -}}
{{- if and (hasPrefix "dns:///" .Values.tokenBroker.address) (not .Values.tokenBroker.ca.configMap) -}}
tokenBroker.address is a dns:/// broker and tokenBroker.ca names no ConfigMap, so the gateway verifies the broker against the host's roots alone; set tokenBroker.ca.configMap to the broker's CA ConfigMap in {{ .Values.gateway.namespace }} unless its certificate chains to a root the host trusts
{{- end -}}
{{- end -}}

{{- /*
The Pod Security Admission labels of a namespace, from a map of mode to level; a mode set to "" has none.
*/ -}}
{{- define "mvmd.podSecurityLabels" -}}
{{- range $mode, $level := . }}
{{- if $level }}
pod-security.kubernetes.io/{{ $mode }}: {{ $level | quote }}
{{- end }}
{{- end }}
{{- end }}
