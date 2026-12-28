{{/* The container's environment: the GHM_* settings, then extraEnv. */}}
{{- define "ghmirror.env" -}}
- name: GHM_DATA_DIR
  value: /data
- name: GHM_HTTP_ADDR
  value: ":8080"
- name: GHM_OPS_ADDR
  value: ":9090"
- name: GHM_PUBLIC_URL
  value: {{ .Values.publicUrl | quote }}
- name: GHM_APP_ID
  value: {{ int64 .Values.github.appId | quote }}
- name: GHM_APP_KEY_FILE
  value: /etc/ghmirror/github/private-key.pem
- name: GHM_OIDC_ISSUER
  value: {{ .Values.oidc.issuer | quote }}
- name: GHM_OIDC_CLIENT_ID
  value: {{ .Values.oidc.clientId | quote }}
{{- if .Values.oidc.clientSecret.existingSecret }}
- name: GHM_OIDC_CLIENT_SECRET_FILE
  value: /etc/ghmirror/oidc/client-secret
{{- end }}
{{- if .Values.oidc.clientKey.existingSecret }}
- name: GHM_OIDC_CLIENT_KEY_FILE
  value: /etc/ghmirror/oidc/client-key.pem
{{- end }}
{{- with .Values.oidc.machineAudience }}
- name: GHM_OIDC_MACHINE_AUDIENCE
  value: {{ . | quote }}
{{- end }}
{{- with .Values.include }}
- name: GHM_INCLUDE
  value: {{ join "," . | quote }}
{{- end }}
{{- with .Values.exclude }}
- name: GHM_EXCLUDE
  value: {{ join "," . | quote }}
{{- end }}
{{- if .Values.skipArchived }}
- name: GHM_SKIP_ARCHIVED
  value: "true"
{{- end }}
{{- if .Values.skipForks }}
- name: GHM_SKIP_FORKS
  value: "true"
{{- end }}
{{- with .Values.pollInterval }}
- name: GHM_POLL_INTERVAL
  value: {{ . | quote }}
{{- end }}
{{- if .Values.workers }}
- name: GHM_WORKERS
  value: {{ int64 .Values.workers | quote }}
{{- end }}
{{- with .Values.retention }}
- name: GHM_RETENTION
  value: {{ . | quote }}
{{- end }}
{{- with .Values.minFree }}
- name: GHM_MIN_FREE
  value: {{ . | quote }}
{{- end }}
{{- if .Values.lfs.enabled }}
- name: GHM_LFS
  value: "true"
{{- if include "ghmirror.lfsVolume" . }}
- name: GHM_LFS_DIR
  value: /lfs
{{- end }}
{{- with .Values.lfs.maxObject }}
- name: GHM_LFS_MAX_OBJECT
  value: {{ . | quote }}
{{- end }}
{{- with .Values.lfs.maxTotal }}
- name: GHM_LFS_MAX_TOTAL
  value: {{ . | quote }}
{{- end }}
{{- with .Values.lfs.minFree }}
- name: GHM_LFS_MIN_FREE
  value: {{ . | quote }}
{{- end }}
{{- end }}
{{- if .Values.archive.issues }}
- name: GHM_ARCHIVE_ISSUES
  value: "true"
{{- end }}
{{- if .Values.archive.pulls }}
- name: GHM_ARCHIVE_PULLS
  value: "true"
{{- end }}
{{- if .Values.archive.releases }}
- name: GHM_ARCHIVE_RELEASES
  value: "true"
{{- end }}
{{- with .Values.logLevel }}
- name: GHM_LOG_LEVEL
  value: {{ . | quote }}
{{- end }}
{{- with .Values.healthcheckPingUrl }}
- name: GHM_HEALTHCHECK_PING_URL
  value: {{ . | quote }}
{{- end }}
{{- with .Values.otlp.endpoint }}
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ . | quote }}
{{- end }}
{{- with .Values.extraEnv }}
{{ toYaml . }}
{{- end }}
{{- end }}
