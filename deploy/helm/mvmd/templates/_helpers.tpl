{{/* The labels every object of the chart carries. */}}
{{- define "mvmd.labels" -}}
app.kubernetes.io/part-of: mvmd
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

{{/* The directory of the gateway's control socket on the node, shared by the gateway and the node agent. */}}
{{- define "mvmd.gatewayRunDir" -}}/run/sluice{{- end -}}

{{/* egressControl is "true" when the node agent sets the gateway's table. */}}
{{- define "mvmd.egressControl" -}}
{{- if and .Values.gateway.enabled .Values.gateway.listenAddress -}}true{{- end -}}
{{- end -}}

{{/* The webhook's Service name, its namespace's DNS name and its serving Secret. */}}
{{- define "mvmd.webhookService" -}}mvm-controller{{- end -}}
{{- define "mvmd.webhookSecret" -}}mvm-controller-tls{{- end -}}
