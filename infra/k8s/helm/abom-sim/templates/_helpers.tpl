{{- define "abomsim.name" -}}{{ .Release.Name }}{{- end -}}
{{- define "abomsim.labels" -}}
app.kubernetes.io/name: abom-sim
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}
{{- /* What selects the simulator's pod: its Deployment, its Service, its NetworkPolicy and the ServiceMonitor. */ -}}
{{- define "abomsim.selector" -}}
{app.kubernetes.io/name: abom-sim, app.kubernetes.io/instance: {{ .Release.Name }}}
{{- end -}}
{{- define "abomsim.image" -}}{{ .Values.image.repository }}:{{ .Values.image.tag }}{{- end -}}
{{- /* Where a pod runs: the nodeSelector and tolerations placement names. */ -}}
{{- define "abomsim.placement" -}}
{{- with .nodeSelector }}
nodeSelector: {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .tolerations }}
tolerations: {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}
{{- /* ABOM's pods that reach the simulator, in ABOM's namespace, as ABOM's chart labels them: its coordinator and
   egress proxy by its release, and its Prometheus as the Prometheus Operator labels the pods of the Prometheus
   ABOM's chart names monitoring-prometheus, whatever its release is called. Called with the role. */ -}}
{{- define "abomsim.peer" -}}
{{- $abom := .root.Values.abom -}}
{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: {{ $abom.namespace }}}}, podSelector: {matchLabels:
{{- if eq .role "prometheus" }} {app.kubernetes.io/name: prometheus, operator.prometheus.io/name: monitoring-prometheus}}}
{{- else }} {app.kubernetes.io/instance: {{ $abom.release }}, app.kubernetes.io/component: {{ .role }}}}}
{{- end }}
{{- end -}}
