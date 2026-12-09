{{- define "akf.labels" -}}
app.kubernetes.io/name: akf
app.kubernetes.io/instance: {{ .Release.Name }}
akf.workspace: {{ .Values.workspaceId | quote }}
{{- end }}

{{- define "akf.configMapName" -}}
{{ .Values.config.existingConfigMap | default (printf "%s-config" .Release.Name) }}
{{- end }}

{{/* image.digest wins over image.tag. An empty tag is the chart appVersion. */}}
{{- define "akf.image" -}}
{{- if .Values.image.digest -}}
{{ .Values.image.repository }}@{{ .Values.image.digest }}
{{- else -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}
{{- end }}

{{- define "akf.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{ .Values.serviceAccount.name | default (printf "%s-akf" .Release.Name) }}
{{- else -}}
{{ .Values.serviceAccount.name | default "default" }}
{{- end -}}
{{- end }}

{{/*
The config file. The ConfigMap and the migration job's hook copy both render
this template, so the two cannot drift. The chart's workspace values win over
the same keys in config.extra.
*/}}
{{- define "akf.configFile" -}}
{{- $ws := dict "workspace_id" .Values.workspaceId }}
{{- with .Values.knowledge.owner }}{{ $_ := set $ws "knowledge_owner" . }}{{ end }}
{{- with .Values.knowledge.repo }}{{ $_ := set $ws "knowledge_repo" . }}{{ end }}
{{- with .Values.knowledge.branch }}{{ $_ := set $ws "default_branch" . }}{{ end }}
{{- $file := merge (dict "workspace" $ws) (deepCopy .Values.config.extra) }}
{{- toYaml $file }}
{{- end }}

{{/*
Values with no safe default. Every workload template includes this, so a
missing value fails the render with a message instead of a crashlooping pod.
*/}}
{{- define "akf.validate" -}}
{{- if not .Values.workspaceId }}
{{- fail "set workspaceId: the one workspace this release serves (see docs/runbooks/install-kubernetes.md)" }}
{{- end }}
{{- if not .Values.env.databaseUrlSecret }}
{{- fail "set env.databaseUrlSecret: a Secret holding the akf_app database URL" }}
{{- end }}
{{- if not .Values.env.installerDatabaseUrlSecret }}
{{- fail "set env.installerDatabaseUrlSecret: a Secret holding the installer database URL for the migration job" }}
{{- end }}
{{- if and .Values.worker.enabled (not .Values.config.existingConfigMap) (not (and .Values.knowledge.owner .Values.knowledge.repo)) }}
{{- fail "set knowledge.owner and knowledge.repo: the GitHub knowledge repository the worker publishes from (see docs/runbooks/install-kubernetes.md)" }}
{{- end }}
{{- if and .Values.worker.enabled (not .Values.env.extraSecret) (not .Values.worker.extraSecret) }}
{{- fail "set worker.extraSecret (or the shared env.extraSecret): the worker needs GITHUB_APP_ID, GITHUB_APP_INSTALLATION_ID and GITHUB_APP_PRIVATE_KEY from a Secret (see docs/runbooks/install-kubernetes.md)" }}
{{- end }}
{{- if not (has .Values.logLevel (list "debug" "info" "warn" "error")) }}
{{- fail "logLevel must be debug, info, warn or error" }}
{{- end }}
{{- if not (has .Values.factoryd.probeScheme (list "HTTP" "HTTPS")) }}
{{- fail "factoryd.probeScheme must be HTTP or HTTPS" }}
{{- end }}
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
- name: AKF_LOG_LEVEL
  value: {{ .Values.logLevel | quote }}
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

{{/*
Secrets loaded as environment variables into one workload: the shared
env.extraSecret (if set) and the workload's own extraSecret (if set). Call
with (dict "root" . "secret" .Values.worker.extraSecret).
*/}}
{{- define "akf.envFrom" -}}
{{- $names := list }}
{{- with .root.Values.env.extraSecret }}{{ $names = append $names . }}{{ end }}
{{- if and .secret (not (has .secret $names)) }}{{ $names = append $names .secret }}{{ end }}
{{- if $names }}
envFrom:
{{- range $names }}
  - secretRef:
      name: {{ . }}
{{- end }}
{{- end }}
{{- end }}

{{/* Temporal dial settings, the same on factoryd and the worker. */}}
{{- define "akf.temporalEnv" -}}
{{- with .Values.temporal.address }}
- name: TEMPORAL_ADDRESS
  value: {{ . | quote }}
{{- end }}
{{- with .Values.temporal.namespace }}
- name: TEMPORAL_NAMESPACE
  value: {{ . | quote }}
{{- end }}
{{- with .Values.temporal.taskQueue }}
- name: TEMPORAL_TASK_QUEUE
  value: {{ . | quote }}
{{- end }}
{{- with .Values.temporal.tls.cert }}
- name: TEMPORAL_TLS_CERT
  value: {{ . | quote }}
{{- end }}
{{- with .Values.temporal.tls.key }}
- name: TEMPORAL_TLS_KEY
  value: {{ . | quote }}
{{- end }}
{{- with .Values.temporal.tls.ca }}
- name: TEMPORAL_TLS_CA
  value: {{ . | quote }}
{{- end }}
{{- with .Values.temporal.tls.serverName }}
- name: TEMPORAL_TLS_SERVER_NAME
  value: {{ . | quote }}
{{- end }}
{{- end }}

{{/*
Pod template metadata and pod-level settings shared by every workload.
Call with (dict "root" . "component" "x" "checksum" true|false).
checksum adds a hash of the chart's config file so a config change rolls the pods.
*/}}
{{- define "akf.podMetadata" -}}
labels:
  {{- include "akf.labels" .root | nindent 2 }}
  app.kubernetes.io/component: {{ .component }}
  {{- with .root.Values.podLabels }}
  {{- toYaml . | nindent 2 }}
  {{- end }}
{{- $a := deepCopy .root.Values.podAnnotations }}
{{- if and .checksum (not .root.Values.config.existingConfigMap) }}
{{- $_ := set $a "checksum/config" (include "akf.configFile" .root | sha256sum) }}
{{- end }}
{{- with $a }}
annotations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end }}

{{/* Image pull secrets. */}}
{{- define "akf.imagePullSecrets" -}}
{{- with .Values.imagePullSecrets }}
imagePullSecrets:
  {{- toYaml . | nindent 2 }}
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

{{/*
A probe from values. factoryd.probeScheme sets httpGet.scheme on factoryd's
probes unless the probe names one. Call with (dict "probe" $p "scheme" "HTTP").
*/}}
{{- define "akf.probe" -}}
{{- $p := deepCopy .probe }}
{{- if and $p.httpGet .scheme (not $p.httpGet.scheme) }}
{{- $_ := set $p.httpGet "scheme" .scheme }}
{{- end }}
{{- toYaml $p }}
{{- end }}

{{/*
Plain environment variables: the shared extraEnv, then the workload's own.
Call with (dict "root" . "env" .Values.worker.extraEnv).
*/}}
{{- define "akf.extraEnv" -}}
{{- with concat (.root.Values.extraEnv | default list) (.env | default list) }}
{{- toYaml . }}
{{- end }}
{{- end }}

{{/* The writable /tmp volume. Call with the workload's tmp values. */}}
{{- define "akf.tmpVolume" -}}
- name: tmp
  emptyDir:
    {{- with .medium }}
    medium: {{ . }}
    {{- end }}
    {{- with .sizeLimit }}
    sizeLimit: {{ . }}
    {{- end }}
{{- end }}
