{{/* Chart name, overridable. */}}
{{- define "ghmirror.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Full name of the release's objects. */}}
{{- define "ghmirror.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 52 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 52 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 52 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/* Labels that identify the pods. Immutable: they are the StatefulSet selector. */}}
{{- define "ghmirror.selectorLabels" -}}
app.kubernetes.io/name: {{ include "ghmirror.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/* Labels of every object. */}}
{{- define "ghmirror.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "ghmirror.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "ghmirror.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "ghmirror.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "ghmirror.image" -}}
{{- if .Values.image.digest }}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest }}
{{- else }}
{{- printf "%s:%s" .Values.image.repository (default (printf "v%s" .Chart.AppVersion) .Values.image.tag) }}
{{- end }}
{{- end }}

{{/* Name of the ops Service. */}}
{{- define "ghmirror.opsServiceName" -}}
{{ include "ghmirror.fullname" . }}-ops
{{- end }}

{{/* The Prometheus job label the ServiceMonitor produces; the alert rules select on it. */}}
{{- define "ghmirror.job" -}}
{{ include "ghmirror.name" . }}
{{- end }}

{{/* Name of the data PersistentVolumeClaim of the single pod. */}}
{{- define "ghmirror.pvcName" -}}
data-{{ include "ghmirror.fullname" . }}-0
{{- end }}

{{/*
Fail with one clear message listing every required value that is missing,
instead of the first schema or template error.
*/}}
{{- define "ghmirror.validate" -}}
{{- $missing := list }}
{{- if not .Values.publicUrl }}{{ $missing = append $missing "publicUrl (the https URL users reach the mirror at)" }}{{ end }}
{{- if not .Values.github.appId }}{{ $missing = append $missing "github.appId (the GitHub App's numeric ID)" }}{{ end }}
{{- if not .Values.github.privateKey.existingSecret }}{{ $missing = append $missing "github.privateKey.existingSecret (name of the Secret holding the App's private key)" }}{{ end }}
{{- if not .Values.github.privateKey.key }}{{ $missing = append $missing "github.privateKey.key (the key inside that Secret)" }}{{ end }}
{{- if not .Values.oidc.issuer }}{{ $missing = append $missing "oidc.issuer (the OpenID Connect issuer URL)" }}{{ end }}
{{- if not .Values.oidc.clientId }}{{ $missing = append $missing "oidc.clientId (the OIDC client registered for ghmirror)" }}{{ end }}
{{- if .Values.httpRoute.enabled }}
{{- if not .Values.httpRoute.parentRefs }}{{ $missing = append $missing "httpRoute.parentRefs (the Gateways to attach to; required when httpRoute.enabled)" }}{{ end }}
{{- if not .Values.httpRoute.hostnames }}{{ $missing = append $missing "httpRoute.hostnames (required when httpRoute.enabled)" }}{{ end }}
{{- end }}
{{- if and .Values.ingress.enabled (not .Values.ingress.host) }}{{ $missing = append $missing "ingress.host (required when ingress.enabled)" }}{{ end }}
{{- if $missing }}
{{- fail (printf "\n\nghmirror: required values are missing:\n  - %s\n" (join "\n  - " $missing)) }}
{{- end }}
{{- end }}

{{/*
One alerting rule. Arguments: root context, alert name, severity, `for`
(empty: fire at once), expression, description.
*/}}
{{- define "ghmirror.alert" -}}
{{- $root := index . 0 -}}
- alert: {{ index . 1 }}
  expr: {{ index . 4 | quote }}
  {{- with index . 3 }}
  for: {{ . }}
  {{- end }}
  labels:
    severity: {{ index . 2 }}
    {{- with $root.Values.prometheusRule.alertLabels }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  annotations:
    summary: {{ printf "ghmirror: %s" (index . 1 | trimPrefix "Ghmirror" | regexReplaceAll "([a-z0-9])([A-Z])" "${1} ${2}" | lower) | quote }}
    description: {{ index . 5 | quote }}
{{- end }}
