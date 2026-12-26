{{- define "envVars" -}}
- name: MODE
  value: operator
- name: WATCH_NAMESPACE
  valueFrom:
    fieldRef:
      fieldPath: metadata.namespace
- name: OPERATOR_IMAGE
  value: {{ include "operatorImage" . }}
- name: DATABASE_IMAGE
  value: {{ .Values.databaseImage | quote }}
- name: NETWORK_POLICY
  value: {{ .Values.networkPolicy | toJson | quote }}
{{- with .Values.imagePullSecrets }}
{{- $names := list }}
{{- range . }}{{ $names = append $names .name }}{{ end }}
- name: IMAGE_PULL_SECRETS
  value: {{ join "," $names | quote }}
{{- end }}
{{- end -}}
