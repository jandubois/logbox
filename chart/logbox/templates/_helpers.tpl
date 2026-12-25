{{- /*
SPDX-License-Identifier: Apache-2.0
SPDX-FileCopyrightText: SUSE LLC
SPDX-FileCopyrightText: The Rancher Desktop Authors
*/ -}}

{{- define "logbox.labels" -}}
app.kubernetes.io/name: logbox
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "logbox.testStorageLabels" -}}
app.kubernetes.io/name: logbox-test-storage
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- /* Host name of publicURL. Logbox doesn't work under a path. */ -}}
{{- define "logbox.host" -}}
{{- $url := required "publicURL is required, such as https://logs.example.com" .Values.publicURL -}}
{{- if not (regexMatch "^https?://[^/?#@]+/?$" $url) -}}
{{- fail "publicURL must have the form https://<host>, without a path" -}}
{{- end -}}
{{- (urlParse $url).hostname -}}
{{- end }}

{{- define "logbox.containerSecurityContext" -}}
readOnlyRootFilesystem: true
allowPrivilegeEscalation: false
capabilities:
  drop: [ALL]
{{- end }}

{{- /* With fsGroup, logbox can read its secrets and versitygw can write to its volume. */ -}}
{{- define "logbox.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
fsGroup: 65532
seccompProfile:
  type: RuntimeDefault
{{- end }}
