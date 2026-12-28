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

{{/*
Name of the data PersistentVolumeClaim. The chart's own is named as the claim
the StatefulSet of chart 0.1.0 made, so that an upgrade can keep that one.
*/}}
{{- define "ghmirror.pvcName" -}}
{{- default (printf "data-%s-0" (include "ghmirror.fullname" .)) .Values.persistence.existingClaim }}
{{- end }}

{{/* Not empty when the Git LFS objects have a volume of their own. */}}
{{- define "ghmirror.lfsVolume" -}}
{{- if and .Values.lfs.enabled .Values.lfs.persistence.enabled }}true{{ end }}
{{- end }}

{{/* Name of the PersistentVolumeClaim of that volume. */}}
{{- define "ghmirror.lfsPvcName" -}}
{{- default (printf "%s-lfs" (include "ghmirror.fullname" .)) .Values.lfs.persistence.existingClaim }}
{{- end }}

{{/*
Refuse, before anything is applied, to upgrade an installation of chart 0.1.0
that was not migrated. Its StatefulSet cannot be changed in place. Its claim
may be taken over only once it is marked to be kept: Flux takes ownership of
existing objects by itself, and a rollback would then delete the claim.
`lookup` finds nothing without a cluster (helm template, helm lint).
*/}}
{{- define "ghmirror.validateMigration" -}}
{{- $help := "Nothing was changed. Follow \"Upgrading from 0.1.0\" in https://github.com/justin13888/ghmirror#upgrading-from-010" }}
{{- $name := include "ghmirror.fullname" . }}
{{- if dig "spec" "volumeClaimTemplates" list (lookup "apps/v1" "StatefulSet" .Release.Namespace $name) }}
{{- fail (printf "\n\nghmirror: StatefulSet %s was made by chart 0.1.0 and cannot be upgraded in place. %s\n" $name $help) }}
{{- end }}
{{- if not .Values.persistence.existingClaim }}
{{- $pvc := lookup "v1" "PersistentVolumeClaim" .Release.Namespace (include "ghmirror.pvcName" .) }}
{{- if and $pvc (ne (dig "metadata" "annotations" "helm.sh/resource-policy" "" $pvc) "keep") }}
{{- fail (printf "\n\nghmirror: PersistentVolumeClaim %s exists without the annotation helm.sh/resource-policy=keep, so Helm could delete it. %s\n" (include "ghmirror.pvcName" .) $help) }}
{{- end }}
{{- end }}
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
{{- if and (not .Values.oidc.clientSecret.existingSecret) (not .Values.oidc.clientKey.existingSecret) }}{{ $missing = append $missing "oidc.clientSecret.existingSecret (name of the Secret holding the OIDC client secret; or oidc.clientKey.existingSecret, for a provider that enforces FAPI 2.0)" }}{{ end }}
{{- if .Values.httpRoute.enabled }}
{{- if not .Values.httpRoute.parentRefs }}{{ $missing = append $missing "httpRoute.parentRefs (the Gateways to attach to; required when httpRoute.enabled)" }}{{ end }}
{{- if not .Values.httpRoute.hostnames }}{{ $missing = append $missing "httpRoute.hostnames (required when httpRoute.enabled)" }}{{ end }}
{{- end }}
{{- if and .Values.ingress.enabled (not .Values.ingress.host) }}{{ $missing = append $missing "ingress.host (required when ingress.enabled)" }}{{ end }}
{{- if and .Values.networkPolicy.enabled .Values.serviceMonitor.enabled (not .Values.networkPolicy.opsFrom) }}{{ $missing = append $missing "networkPolicy.opsFrom (the peers allowed to scrape port 9090, such as your Prometheus namespace; without it the NetworkPolicy blocks the ServiceMonitor's scrapes)" }}{{ end }}
{{- if $missing }}
{{- fail (printf "\n\nghmirror: required values are missing:\n  - %s\n" (join "\n  - " $missing)) }}
{{- end }}
{{- if and .Values.oidc.clientSecret.existingSecret .Values.oidc.clientKey.existingSecret }}
{{- fail "\n\nghmirror: set only one of oidc.clientSecret.existingSecret and oidc.clientKey.existingSecret\n" }}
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
    summary: {{ printf "ghmirror: %s" (regexReplaceAll "([a-z0-9])([A-Z])" (index . 1 | trimPrefix "Ghmirror") "${1} ${2}" | lower) | quote }}
    description: {{ index . 5 | quote }}
{{- end }}

{{/*
Seconds in a ghmirror duration (docs/spec/10-config.md): Go units with an
optional day count, such as 90s, 2m, 1d12h or 1.5h. Sub-second units count
as nothing.
*/}}
{{- define "ghmirror.durationSeconds" -}}
{{- $total := 0.0 }}
{{- range regexFindAll "[0-9.]+(ms|us|µs|ns|d|h|m|s)" . -1 }}
{{- $n := regexFind "^[0-9.]+" . | float64 }}
{{- $unit := regexFind "[a-zµ]+$" . }}
{{- $factor := get (dict "d" 86400.0 "h" 3600.0 "m" 60.0 "s" 1.0) $unit | default 0.0 }}
{{- $total = addf $total (mulf $n $factor) }}
{{- end }}
{{- $total | ceil | int }}
{{- end }}

{{/*
After how many seconds without a completed sync cycle to alert: the value
when it is set, else three poll intervals and at least 15 minutes.
*/}}
{{- define "ghmirror.cycleStaleSeconds" -}}
{{- if .Values.prometheusRule.cycleStaleSeconds }}
{{- int .Values.prometheusRule.cycleStaleSeconds }}
{{- else }}
{{- max 900 (mul 3 (include "ghmirror.durationSeconds" (default "2m" .Values.pollInterval) | int)) }}
{{- end }}
{{- end }}

{{/*
The TCP port of an http(s) URL: the explicit one, else the scheme's default.
*/}}
{{- define "ghmirror.urlPort" -}}
{{- $u := urlParse . }}
{{- $port := regexFind ":[0-9]+$" $u.host | trimPrefix ":" }}
{{- if $port }}{{ $port }}{{ else if eq $u.scheme "http" }}80{{ else }}443{{ end }}
{{- end }}
