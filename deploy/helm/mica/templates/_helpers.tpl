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

{{/* Where the memory VMs share with the node is mounted, on the node and in each micad, a directory for each handler. */}}
{{- define "mica.sharedMemoryDir" -}}/run/mica-memory{{- end -}}

{{/* The directory of the gateway's control socket on the node, shared by the gateway and the node agent. */}}
{{- define "mica.gatewayRunDir" -}}/run/sluice{{- end -}}

{{/* The CSI driver of the containers' gateway sockets (ADR 0261), as mica-node names itself, and its directory on the node. */}}
{{- define "mica.socketDriver" -}}gateway-socket.sandbox.garam.sh{{- end -}}
{{- define "mica.socketDriverDir" -}}
{{- printf "%s/plugins/%s" (clean .Values.node.kubelet.rootDir) (include "mica.socketDriver" .) -}}
{{- end -}}

{{/* egressControl is "true" when the node agent sets the gateway's table. */}}
{{- define "mica.egressControl" -}}
{{- if and .Values.gateway.enabled .Values.gateway.listenAddress -}}true{{- end -}}
{{- end -}}

{{/*
mica.limitedNameArgs is the gateway's --limited-name arguments, one of gateway.limitedNames each, and
fails the render for a value that is not a list of {name, ports}. gateway.yaml and checks.yaml both
include it, since Helm renders gateway.yaml first.
*/}}
{{- define "mica.limitedNameArgs" -}}
{{- if not (or (kindIs "invalid" .Values.gateway.limitedNames) (kindIs "slice" .Values.gateway.limitedNames)) -}}
{{- fail "gateway.limitedNames must be a list" -}}
{{- end -}}
{{- $limited := dict -}}
{{- $label := "[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?" -}}
{{- range $entry := .Values.gateway.limitedNames -}}
{{- if not (kindIs "map" $entry) -}}
{{- fail (printf "gateway.limitedNames holds %q, which is not {name, ports}; leave the list empty to limit none" (toString $entry)) -}}
{{- end -}}
{{- $name := toString $entry.name -}}
{{- if or (not (kindIs "string" $entry.name)) (not (regexMatch (printf "^%s(\\.%s)*$" $label $label) $name)) (regexMatch "(^|\\.)[0-9]+$" $name) (gt (len $name) 253) -}}
{{- fail (printf "gateway.limitedNames holds the name %q, which is not a lowercase DNS name" $name) -}}
{{- end -}}
{{- if hasKey $limited $name -}}
{{- fail (printf "gateway.limitedNames names %s twice" $name) -}}
{{- end -}}
{{- $_ := set $limited $name true -}}
{{- if not (and (kindIs "slice" $entry.ports) $entry.ports) -}}
{{- fail (printf "gateway.limitedNames: ports of %s must be a list of one port or more" $name) -}}
{{- end -}}
{{- range $p := $entry.ports -}}
{{- if or (not (or (kindIs "int64" $p) (kindIs "int" $p) (kindIs "float64" $p))) (lt (float64 $p) 1.0) (gt (float64 $p) 65535.0) (ne (float64 $p) (floor $p)) -}}
{{- fail (printf "gateway.limitedNames: ports of %s hold %q, which is not a port from 1 to 65535" $name (toString $p)) -}}
{{- end -}}
{{- end -}}
{{- printf "- --limited-name=%s=%s\n" $name (join "," $entry.ports) -}}
{{- end -}}
{{- end -}}

{{/*
mica.gatewayVersion is the version gateway.image.tag names, a digest after it read past, and empty
for a tag that is no version, such as a digest alone. A tag whose dev number is followed by a
letter or a hyphen, such as v0.1.0-dev.9-amd64, is read as none: semver orders that identifier as
text, after every number.
*/}}
{{- define "mica.gatewayVersion" -}}
{{- $tag := regexReplaceAll "@sha256:[0-9a-f]{64}$" (toString .Values.gateway.image.tag) "" -}}
{{- if and (regexMatch "^v?[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9A-Za-z.-]+)?$" $tag) (not (regexMatch "-dev\\.[0-9]+[A-Za-z-]" $tag)) -}}{{- $tag -}}{{- end -}}
{{- end -}}

{{/*
mica.gatewayTCP is "true" where a workspace's TCP to other ports than 80, 443 and 53 goes to the
gateway (ADR 0231): egress control, gateway.transparent.tcpPort set, and a gateway release that
serves it. A tag mica.gatewayVersion reads no version from counts as a release that does not.
*/}}
{{- define "mica.gatewayTCP" -}}
{{- $version := include "mica.gatewayVersion" . -}}
{{- if and (include "mica.egressControl" .) .Values.gateway.transparent.tcpPort $version -}}
{{- if semverCompare ">=0.1.0-dev.8" $version -}}true{{- end -}}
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
