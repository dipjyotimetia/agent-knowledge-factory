{{- define "akf.labels" -}}
app.kubernetes.io/name: akf
app.kubernetes.io/instance: {{ .Release.Name }}
akf.workspace: {{ .Values.workspaceId | quote }}
{{- end }}

{{- define "akf.configMapName" -}}
{{ .Values.config.existingConfigMap | default (printf "%s-config" .Release.Name) }}
{{- end }}

{{- define "akf.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag }}
{{- end }}

{{- define "akf.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 65532
seccompProfile:
  type: RuntimeDefault
{{- end }}

{{- define "akf.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: ["ALL"]
{{- end }}

{{/* Variables shared by factoryd, factory-worker and the migration job. */}}
{{- define "akf.commonEnv" -}}
- name: AKF_WORKSPACE_ID
  value: {{ .Values.workspaceId | quote }}
- name: AKF_CONFIG
  value: /config/config.yaml
- name: AKF_LOG_FORMAT
  value: {{ .Values.logFormat | quote }}
{{- if .Values.otlpEndpoint }}
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ .Values.otlpEndpoint | quote }}
{{- end }}
{{- if .Values.env.embeddingSecret }}
- name: AKF_EMBEDDINGS_API_KEY
  valueFrom:
    secretKeyRef:
      name: {{ .Values.env.embeddingSecret }}
      key: {{ .Values.env.embeddingSecretKey }}
{{- end }}
{{- end }}
