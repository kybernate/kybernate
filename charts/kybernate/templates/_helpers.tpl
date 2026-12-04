{{- define "kybernate.name" -}}
{{- .Chart.Name -}}
{{- end -}}

{{- define "kybernate.labels" -}}
app.kubernetes.io/name: {{ include "kybernate.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "kybernate.nodeAgent.name" -}}
{{- printf "%s-node-agent" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "kybernate.nodeAgent.selectorLabels" -}}
app.kubernetes.io/name: {{ include "kybernate.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: node-agent
{{- end -}}

{{- define "kybernate.nodeAgent.image" -}}
{{- printf "%s:%s" .Values.nodeAgent.image.repository (.Values.nodeAgent.image.tag | default .Chart.AppVersion) -}}
{{- end -}}

{{/* Non-empty if GPU leases are enabled; they need the device plugin. */}}
{{- define "kybernate.leases" -}}
{{- if and .Values.nodeAgent.enabled .Values.nodeAgent.devicePlugin.enabled .Values.nodeAgent.leases.enabled -}}true{{- end -}}
{{- end -}}

{{/*
The node agent installs Kybernate's containerd shim and kybernate-launch on
the host when the disk tier or launch jobs need them.
*/}}
{{- define "kybernate.installShim" -}}
{{- with .Values.nodeAgent.leases -}}
{{- if and (include "kybernate.leases" $) .shim.install (or .disk.enabled .launchJob) -}}true{{- end -}}
{{- end -}}
{{- end -}}

{{- define "kybernate.gateway.name" -}}
{{- printf "%s-gateway" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "kybernate.gateway.selectorLabels" -}}
app.kubernetes.io/name: {{ include "kybernate.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: gateway
{{- end -}}

{{- define "kybernate.gateway.image" -}}
{{- printf "%s:%s" .Values.gateway.image.repository (.Values.gateway.image.tag | default .Chart.AppVersion) -}}
{{- end -}}

{{/* Arguments for the registry, for the node agent and the gateway. */}}
{{- define "kybernate.registry.args" -}}
{{- with .Values.registry }}
{{- if .repository }}
- --registry={{ .repository }}
{{- if .plainHTTP }}
- --registry-plain-http
{{- end }}
{{- if .secretName }}
- --registry-credentials=/etc/kybernate/registry/.dockerconfigjson
{{- end }}
{{- if .caSecretName }}
- --registry-ca=/etc/kybernate/registry-ca/ca.crt
{{- end }}
{{- end }}
{{- end }}
{{- end }}

{{- define "kybernate.registry.mounts" -}}
{{- with .Values.registry }}
{{- if and .repository .secretName }}
- name: registry-credentials
  mountPath: /etc/kybernate/registry
  readOnly: true
{{- end }}
{{- if and .repository .caSecretName }}
- name: registry-ca
  mountPath: /etc/kybernate/registry-ca
  readOnly: true
{{- end }}
{{- end }}
{{- end }}

{{- define "kybernate.registry.volumes" -}}
{{- with .Values.registry }}
{{- if and .repository .secretName }}
- name: registry-credentials
  secret:
    secretName: {{ .secretName }}
{{- end }}
{{- if and .repository .caSecretName }}
- name: registry-ca
  secret:
    secretName: {{ .caSecretName }}
{{- end }}
{{- end }}
{{- end }}
