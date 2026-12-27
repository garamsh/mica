{{/*
The labels every object of the chart carries. app.kubernetes.io/version is the release, which mica
cluster upgrade-check reads (ADR 0188 item 6); a selector never uses it, since it changes at each upgrade.
*/}}
{{- define "mica.labels" -}}
app.kubernetes.io/part-of: mica
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{/* image renders an image of the chart's own: its repository and its tag, the chart's appVersion when empty. */}}
{{- define "mica.image" -}}
{{- printf "%s:%s" .image.repository (default .root.Chart.AppVersion .image.tag) -}}
{{- end -}}

{{/* runSocket is the runtime API socket of a handler's micad. */}}
{{- define "mica.runtimeSocket" -}}
{{- printf "/run/mica/%s/micad.sock" . -}}
{{- end -}}

{{/* The directory of the handlers' rendered micad configurations in the node agent's Pod. */}}
{{- define "mica.renderedConfigDir" -}}/run/micad-config{{- end -}}

{{/* The directory of the gateway's control socket on the node, shared by the gateway and the node agent. */}}
{{- define "mica.gatewayRunDir" -}}/run/sluice{{- end -}}

{{/* egressControl is "true" when the node agent sets the gateway's table. */}}
{{- define "mica.egressControl" -}}
{{- if and .Values.gateway.enabled .Values.gateway.listenAddress -}}true{{- end -}}
{{- end -}}

{{/*
mica.gatewayTCP is "true" where a workspace's TCP to other ports than 80, 443 and 53 goes to the
gateway (ADR 0231): egress control, gateway.transparent.tcpPort set, and a gateway release that
serves it. A digest after the tag's version is read past; a tag that is then no version, such as a
digest alone, counts as a release that does not serve it.
*/}}
{{- define "mica.gatewayTCP" -}}
{{- $tag := regexReplaceAll "@sha256:[0-9a-f]{64}$" (toString .Values.gateway.image.tag) "" -}}
{{- if and (include "mica.egressControl" .) .Values.gateway.transparent.tcpPort (regexMatch "^v?[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9A-Za-z.-]+)?$" $tag) -}}
{{- if semverCompare ">=0.1.0-dev.8" $tag -}}true{{- end -}}
{{- end -}}
{{- end -}}

{{/*
mica.gatewayTagWarning is the warning where node.egressForbidden is set and the gateway's tag alone
keeps internet egress off, and empty otherwise (checks.yaml, NOTES.txt).
*/}}
{{- define "mica.gatewayTagWarning" -}}
{{- if and .Values.node.egressForbidden (include "mica.egressControl" .) .Values.gateway.transparent.tcpPort (not (include "mica.gatewayTCP" .)) -}}
node.egressForbidden is set, but gateway.image.tag {{ toString .Values.gateway.image.tag | quote }} is not read as v0.1.0-dev.8 or later, so internet egress is not turned on; use a version tag of v0.1.0-dev.8 or later, with or without @sha256:<digest> after it
{{- end -}}
{{- end -}}

{{/*
mica.capabilities is the value of the annotation sandbox.garam.sh/capabilities on the RuntimeClass named
by the context's "class" (ADR 0194 item 6): runtimeClassCapabilities.<class> when the operator sets it,
empty for none, and otherwise what every node of the class serves. node-api and node-wake need the node
API, which is served once node.nodeAPI.tlsSecretName is set; egress needs the gateway's table set by the
node agent (mica.egressControl). internet-egress also needs the installation's own ranges
(node.egressForbidden) and the gateway's TCP listener (mica.gatewayTCP). grow-disk is never announced: the root disk does not grow.
*/}}
{{- define "mica.capabilities" -}}
{{- $root := .root -}}
{{- if hasKey $root.Values.runtimeClassCapabilities .class -}}
{{- index $root.Values.runtimeClassCapabilities .class -}}
{{- else -}}
{{- $caps := list -}}
{{- if $root.Values.node.nodeAPI.tlsSecretName -}}{{- $caps = concat $caps (list "node-api/v1" "node-wake/v1") -}}{{- end -}}
{{- $caps = concat $caps (list "suspend-memory/v1" "snapshot/v1" "template-restore/v1" "plugins/v1" "display/v1") -}}
{{- if include "mica.egressControl" $root -}}{{- $caps = append $caps "egress/v1" -}}{{- end -}}
{{- if and (include "mica.gatewayTCP" $root) $root.Values.node.egressForbidden -}}{{- $caps = append $caps "internet-egress/v1" -}}{{- end -}}
{{- $caps = concat $caps (list "trust-policy/v1" "multi-container/v1" "claim-volume/v1") -}}
{{- join "," $caps -}}
{{- end -}}
{{- end -}}

{{/* The webhook's Service name, its namespace's DNS name and its serving Secret. */}}
{{- define "mica.webhookService" -}}mica-controller{{- end -}}
{{- define "mica.webhookSecret" -}}mica-controller-tls{{- end -}}

{{/*
mica.tokenBrokerCAWarning is the warning for a dns:/// tokenBroker.address without tokenBroker.ca, and
empty otherwise (checks.yaml, NOTES.txt).
*/}}
{{- define "mica.tokenBrokerCAWarning" -}}
{{- if and (hasPrefix "dns:///" .Values.tokenBroker.address) (not .Values.tokenBroker.ca.configMap) -}}
tokenBroker.address is a dns:/// broker and tokenBroker.ca names no ConfigMap, so the gateway verifies the broker against the host's roots alone; set tokenBroker.ca.configMap to the broker's CA ConfigMap in {{ .Values.gateway.namespace }} unless its certificate chains to a root the host trusts
{{- end -}}
{{- end -}}

{{- /*
The Pod Security Admission labels of a namespace, from a map of mode to level; a mode set to "" has none.
*/ -}}
{{- define "mica.podSecurityLabels" -}}
{{- range $mode, $level := . }}
{{- if $level }}
pod-security.kubernetes.io/{{ $mode }}: {{ $level | quote }}
{{- end }}
{{- end }}
{{- end }}
