{{- define "name" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "labels" -}}
{{- with .Values.labels }}
{{- toYaml . }}
{{ end -}}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end -}}

{{- define "selectorLabels" -}}
app.kubernetes.io/name: {{ include "name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "operatorImage" -}}
"{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}{{ include "fipsSuffix" . }}"
{{- end -}}

{{- define "databaseImage" -}}
{{- if and .Values.fips (contains "@" .Values.databaseImage) -}}
{{- fail "with fips, databaseImage needs a tag instead of a digest, because -fips is added to it" -}}
{{- end -}}
"{{ .Values.databaseImage }}{{ include "fipsSuffix" . }}"
{{- end -}}

{{- define "fipsSuffix" -}}
{{- if .Values.fips -}}-fips{{- end -}}
{{- end -}}
