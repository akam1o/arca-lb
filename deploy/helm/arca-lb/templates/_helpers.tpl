{{- define "arca-lb.namespace" -}}
{{- .Release.Namespace -}}
{{- end -}}

{{- define "arca-lb.labels" -}}
app.kubernetes.io/part-of: arca-lb
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "arca-lb.selectorLabels" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- end -}}

{{- define "arca-lb.operatorImage" -}}
{{- $tag := default .Chart.AppVersion .Values.operator.image.tag -}}
{{- printf "%s:%s" .Values.operator.image.repository $tag -}}
{{- end -}}

{{- define "arca-lb.agentImage" -}}
{{- $tag := default .Chart.AppVersion .Values.agent.image.tag -}}
{{- printf "%s:%s" .Values.agent.image.repository $tag -}}
{{- end -}}
