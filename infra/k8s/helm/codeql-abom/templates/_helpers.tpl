{{- define "abom.name" -}}{{ .Release.Name }}{{- end -}}
{{- define "abom.labels" -}}
app.kubernetes.io/name: codeql-abom
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}
{{- /* What selects the coordinator's pod: its Deployment, its Service and the NetworkPolicy. */ -}}
{{- define "abom.coordinatorSelector" -}}
{app.kubernetes.io/instance: {{ .Release.Name }}, app.kubernetes.io/component: coordinator}
{{- end -}}
{{- define "abom.image" -}}{{ .Values.image.repository }}:{{ .Values.image.tag }}{{ with .Values.image.digest }}@{{ . }}{{ end }}{{- end -}}
{{- /* The worker pools, in the order serve names them: each one's key under workers and
   serviceAccounts, its ServiceAccount's name after the release, the prefix of serve's flags, its
   egress listener's port and that listener's metrics port, and whether its pods run an agent. */ -}}
{{- define "abom.pools" -}}
- {key: discovery, name: discovery, account: worker-discovery, flags: worker, port: 3129, metricsPort: 4129}
- {key: qlaasTest, name: qlaas-test, account: worker-qlaas-test, flags: test-worker, port: 3130, metricsPort: 4130}
- {key: qlaasRun, name: qlaas-run, account: worker-qlaas-run, flags: run-worker, port: 3131, metricsPort: 4131}
- {key: authoring, name: authoring, account: worker-authoring, flags: authoring-worker, port: 3128, metricsPort: 4128, agent: true}
{{- end -}}
{{- /* The hosts one pool's listener of the egress proxy admits, comma-separated: its own, and every
   pool's, the object store's among them where it is public. Empty is no listener at all. Called with
   (dict "pool" $pool "root" $). */ -}}
{{- define "abom.egressAllow" -}}
{{- $v := .root.Values -}}
{{- $hosts := concat (index $v.egressProxy.allow .pool.key | default list) $v.egressProxy.everyPool -}}
{{- if not $v.objectStore.endpoint -}}
{{- $hosts = append $hosts (include "abom.s3Host" $v.objectStore) -}}
{{- end -}}
{{- join "," (uniq $hosts) -}}
{{- end -}}
{{- /* The host S3 is reached at for objectStore, as the AWS SDK addresses a bucket: its own host, or
   the region's where path-style addressing is asked for or the bucket's name cannot be a host label,
   such as one with a dot. The region's host serves every bucket in it. */ -}}
{{- define "abom.s3Host" -}}
{{- if and (not .pathStyle) (regexMatch "^[a-z0-9-]{3,63}$" .bucket) -}}
{{ .bucket }}.s3.{{ .region }}.{{ include "abom.awsDomain" .region }}
{{- else -}}
s3.{{ .region }}.{{ include "abom.awsDomain" .region }}
{{- end -}}
{{- end -}}
{{- /* The DNS domain of a region's AWS partition, as the SDK's partitions name it: China's and each
   closed partition's are their own, and every other region is under amazonaws.com. */ -}}
{{- define "abom.awsDomain" -}}
{{- if hasPrefix "cn-" . -}}amazonaws.com.cn
{{- else if hasPrefix "us-isob-" . -}}sc2s.sgov.gov
{{- else if hasPrefix "us-isof-" . -}}csp.hci.ic.gov
{{- else if hasPrefix "us-iso-" . -}}c2s.ic.gov
{{- else if hasPrefix "eu-isoe-" . -}}cloud.adc-e.uk
{{- else -}}amazonaws.com
{{- end -}}
{{- end -}}
{{- /* Non-empty when the listener for sessions runs, which reads api.github.com as its own identity. */ -}}
{{- define "abom.inspecting" -}}
{{- range $pool := fromYamlArray (include "abom.pools" .) }}{{ if $pool.agent }}{{ include "abom.egressAllow" (dict "pool" $pool "root" $) }}{{ end }}{{ end -}}
{{- end -}}
{{- /* Non-empty when any pool has a listener of the egress proxy: without one there is no proxy. */ -}}
{{- define "abom.egressListeners" -}}
{{- range $pool := fromYamlArray (include "abom.pools" .) }}{{ include "abom.egressAllow" (dict "pool" $pool "root" $) }}{{ end -}}
{{- end -}}
{{- /* The hosts every worker reaches directly rather than through its proxy, comma-separated: those
   named, and an object store at an endpoint of its own. */ -}}
{{- define "abom.egressDirect" -}}
{{- $direct := .Values.egressProxy.direct -}}
{{- with .Values.objectStore.endpoint }}{{ $direct = append $direct (urlParse .).hostname }}{{ end -}}
{{- join "," (uniq $direct) -}}
{{- end -}}
{{- /* The image an authoring session's agent runs: the image built with --target authoring. */ -}}
{{- define "abom.agentImage" -}}
{{- $image := .Values.workers.authoring.image -}}
{{- if and .Values.image.digest (not (regexMatch "@sha256:[0-9a-f]{64}$" $image)) -}}
{{- fail "image.digest pins ABOM's image; the authoring image is another build, so name it in workers.authoring.image by its own digest" -}}
{{- end -}}
{{- $image | default (printf "%s-authoring" (include "abom.image" .)) -}}
{{- end -}}
{{- /* The host:port a simulated GitHub is reached at, from simulation.apiUrl, refusing a simulation
   that names no world, no authority, a base read in the clear, or this release's own namespace; empty
   where none is simulated. */ -}}
{{- define "abom.simulated" -}}
{{- with .Values.simulation }}{{ if .enabled }}
{{- $_ := required "simulation.world is required: the world abom-sim serves, as /_sim/identity names it" .world -}}
{{- $_ := required "simulation.caConfigMap is required: a ConfigMap holding the ca.crt abom-sim's certificate chains to" .caConfigMap -}}
{{- if eq .namespace $.Release.Namespace -}}
{{- fail (printf "simulation.namespace is %s, this release's own: abom-sim's chart runs it in a namespace of its own, apart from ABOM" .namespace) -}}
{{- end -}}
{{- if not (hasPrefix "https://" .apiUrl) -}}
{{- fail "simulation.apiUrl must be https: the egress proxy only tunnels, and every worker verifies what it reaches" -}}
{{- end -}}
{{- $host := (urlParse .apiUrl).host -}}
{{- $host }}{{ if not (regexMatch ":[0-9]+$" $host) }}:443{{ end -}}
{{- end }}{{ end -}}
{{- end -}}
{{- /* What selects the egress proxy's pod: its Deployment, its Service and the NetworkPolicies. */ -}}
{{- define "abom.egressSelector" -}}
{app.kubernetes.io/instance: {{ .Release.Name }}, app.kubernetes.io/component: egress-proxy}
{{- end -}}
{{- /* The GitHub Apps the coordinator acts as: each one's key in values, the directory it is copied
   into, and serve's flag naming that directory. */ -}}
{{- define "abom.apps" -}}
- {key: githubApp, dir: github-app, flag: app-dir}
- {key: homeApp, dir: github-app-home, flag: home-app-dir}
{{- end -}}
{{- /* Non-empty when people sign in, by either provider, so every request needs a session. */ -}}
{{- define "abom.signedIn" -}}{{ if ne .Values.signIn.mode "none" }}true{{ end }}{{- end -}}
{{- /* Non-empty when own names an account for the coordinator to declare. It refuses, in declare.Accounts'
   words, what serve would refuse at every start: an include or property scope under no declared account. */ -}}
{{- define "abom.declares" -}}
{{- with .Values.own }}
{{- $orgs := list }}{{ range .orgs }}{{ $orgs = append $orgs (lower .) }}{{ end }}
{{- $accounts := $orgs }}{{ range .users }}{{ $accounts = append $accounts (lower .) }}{{ end }}
{{- range .includes }}
{{- if not (regexMatch "^[^/]+/.+$" .) }}{{ fail (printf "own.includes: %q does not name owner/repo" .) }}{{ end }}
{{- $owner := splitList "/" . | first }}
{{- if not (has (lower $owner) $accounts) }}
{{- fail (printf "own.includes: include %s names %s, which was not declared as an organization or user" . $owner) }}
{{- end }}
{{- end }}
{{- range .properties }}
{{- if not (has (lower .org) $orgs) }}
{{- fail (printf "own.properties: a property scope names %s, which was not declared as an organization" .org) }}
{{- end }}
{{- end }}
{{- if $accounts }}true{{ end }}
{{- end }}
{{- end -}}
{{- /* Where a pod runs: the nodeSelector and tolerations one entry of placement names. */ -}}
{{- define "abom.placement" -}}
{{- with .nodeSelector }}
nodeSelector: {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .tolerations }}
tolerations: {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}
{{- /* The collector the coordinator's traces go to: tracing.endpoint, or else the release's own Tempo over
   OTLP/HTTP. Empty traces nothing. */ -}}
{{- define "abom.tracingEndpoint" -}}
{{- if .Values.tracing.endpoint }}{{ .Values.tracing.endpoint }}
{{- else }}{{ with index .Subcharts "tempo" }}http://{{ include "tempo.fullname" . }}.{{ .Release.Namespace }}.svc:4318{{ end }}
{{- end -}}
{{- end -}}
{{- /* The peers that may read the probe port's metrics: networkPolicy.scrapeFrom, or else the release's own
   Prometheus, as its operator labels the pods. */ -}}
{{- define "abom.scrapeFrom" -}}
{{- with .Values.networkPolicy.scrapeFrom }}{{ toYaml . }}
{{- else }}{{ with index .Subcharts "kube-prometheus-stack" -}}
- podSelector: {matchLabels: {app.kubernetes.io/name: prometheus, operator.prometheus.io/name: {{ include "kube-prometheus-stack.prometheus.crname" . }}}}
{{- end }}{{ end -}}
{{- end -}}
{{- /* The app.kubernetes.io/name of each kind of pod the release's monitoring stack runs, as its chart names it:
   ABOM's own pods share the namespace, so nothing selects the stack's by namespace. */ -}}
{{- define "abom.stackPods" -}}
{{- $names := list }}
{{- with index .Subcharts "kube-prometheus-stack" }}
{{- $names = append $names "prometheus" }}
{{- $names = append $names (printf "%s-prometheus-operator" (include "kube-prometheus-stack.name" .)) }}
{{- with index .Subcharts "grafana" }}{{ $names = append $names (include "grafana.name" .) }}{{ end }}
{{- with index .Subcharts "kube-state-metrics" }}{{ $names = append $names (include "kube-state-metrics.name" .) }}{{ end }}
{{- end }}
{{- with index .Subcharts "tempo" }}{{ $names = append $names (include "tempo.name" .) }}{{ end }}
{{- with index .Subcharts "prometheus-postgres-exporter" }}{{ $names = append $names (include "prometheus-postgres-exporter.name" .) }}{{ end }}
{{- toJson $names }}
{{- end -}}
{{- /* Where each of the stack's pods names its PriorityClass, under the chart that runs it. */ -}}
{{- define "abom.stackPriorities" -}}
- [kube-prometheus-stack, prometheusOperator, priorityClassName]
- [kube-prometheus-stack, prometheus, prometheusSpec, priorityClassName]
- [kube-prometheus-stack, grafana, priorityClassName]
- [kube-prometheus-stack, kube-state-metrics, priorityClassName]
- [kube-prometheus-stack, prometheus-node-exporter, priorityClassName]
- [tempo, priorityClassName]
- [prometheus-postgres-exporter, priorityClassName]
{{- end -}}
