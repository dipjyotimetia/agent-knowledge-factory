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
runAsGroup: 65532
fsGroup: 65532
seccompProfile:
  type: RuntimeDefault
{{- end }}

{{- define "akf.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
privileged: false
runAsNonRoot: true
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

{{/* Selector labels of one component. Call with (dict "root" . "component" "x"). */}}
{{- define "akf.selectorLabels" -}}
app.kubernetes.io/name: akf
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{/* Placement shared by factoryd and the worker. Same argument as akf.selectorLabels. */}}
{{- define "akf.placement" -}}
{{- with .root.Values.nodeSelector }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .root.Values.tolerations }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .root.Values.affinity }}
affinity:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- if .root.Values.topologySpread.enabled }}
topologySpreadConstraints:
{{- range .root.Values.topologySpread.topologyKeys }}
  - maxSkew: 1
    topologyKey: {{ . }}
    whenUnsatisfiable: {{ $.root.Values.topologySpread.whenUnsatisfiable }}
    labelSelector:
      matchLabels:
        {{- include "akf.selectorLabels" (dict "root" $.root "component" $.component) | nindent 8 }}
{{- end }}
{{- end }}
{{- end }}

{{/* Pool settings. Empty values keep the process defaults. */}}
{{- define "akf.databaseEnv" -}}
{{- with .Values.database.maxConns }}
- name: AKF_DB_MAX_CONNS
  value: {{ . | quote }}
{{- end }}
{{- end }}

{{/* Scrape endpoint. A non-loopback address needs the token. */}}
{{- define "akf.metricsEnv" -}}
{{- if .Values.metrics.enabled }}
{{- if not .Values.metrics.tokenSecret }}
{{- fail "metrics.enabled needs metrics.tokenSecret: the scrape endpoint refuses a non-loopback address without a bearer token" }}
{{- end }}
- name: AKF_METRICS_ADDR
  value: {{ printf ":%v" .Values.metrics.port | quote }}
- name: AKF_METRICS_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ .Values.metrics.tokenSecret }}
      key: {{ .Values.metrics.tokenSecretKey }}
{{- end }}
{{- end }}
