{{- define "discordo-web.name" -}}
{{- default "discordo-web" .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "discordo-web.fullname" -}}
{{- $name := default "discordo-web" .Values.nameOverride -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "discordo-web.labels" -}}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
app.kubernetes.io/name: {{ include "discordo-web.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}
