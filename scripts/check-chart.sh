#!/usr/bin/env bash
#
# Lints and renders ABOM's Helm chart and the simulated GitHub's for each profile they ship, and checks
# that the refusals their templates make still refuse.
#
# Nothing else renders the charts before a cluster does, so a template error, or a value the schema
# should have refused, would otherwise first show up as an install that fails or, worse, succeeds.
set -uo pipefail

cd "$(dirname "$0")/.." || exit 1

chart=infra/k8s/helm/codeql-abom
sim_chart=infra/k8s/helm/abom-sim
eks=infra/k8s/eks/values.yaml
# Where the coordinator's traces go when the release runs its own Tempo.
tempo=http://monitoring-tempo.abom.svc:4318
fail=0
profiles=0
refusals=0
note() {
	echo "check-chart: $1"
	fail=1
}
# has [grep options] pattern — whether what is piped in holds the pattern. It reads its input whole first: grep -q
# stopping at the first match ends the pipe while the writer is still writing, which pipefail reads as a failure.
has() {
	local text
	text=$(cat)
	grep -q "$@" <<<"$text"
}
# doc kind name [file] — the object of that kind and name the profile renders, or the file holds.
doc() {
	awk -v kind="$1" -v name="$2" 'function flush() { if (k == kind && n == name) printf "%s", text; text = k = n = "" }
		/^---/ {flush(); next} {text = text $0 "\n"} /^kind: / {k = $2} /^  name: / && n == "" {n = $2} END {flush()}' "${3:-$out}"
}

command -v helm >/dev/null || {
	echo "check-chart: helm is not installed; run scripts/setup-helm.sh"
	exit 1
}

out=$(mktemp)
simout=$(mktemp)
trap 'rm -f "$out" "$simout"' EXIT

helm lint "$chart" >"$out" 2>&1 || { cat "$out"; note "the chart does not lint with its defaults"; }
# The EKS overlay as someone has filled it in; left as shipped, its placeholders are refused below.
filled=(-f "$eks" --set image.repository=111111111111.dkr.ecr.us-east-1.amazonaws.com/codeql-abom --set image.tag=1.0.0
	--set image.digest=sha256:1111111111111111111111111111111111111111111111111111111111111111
	--set workers.authoring.image=111111111111.dkr.ecr.us-east-1.amazonaws.com/codeql-abom:1.0.0-authoring@sha256:2222222222222222222222222222222222222222222222222222222222222222
	--set objectStore.region=us-east-1 --set objectStore.bucket=abom-state
	--set decisions.kmsKey=arn:aws:kms:eu-west-1:111111111111:key/k
	--set signIn.issuer=https://login.microsoftonline.com/tenant/v2.0 --set signIn.clientId=abom
	--set signIn.redirectUrl=https://abom.example/auth/callback --set ingress.host=abom.example
	--set 'networkPolicy.webFrom[0].ipBlock.cidr=10.0.0.0/16'
	--set-string 'ingress.annotations.alb\.ingress\.kubernetes\.io/certificate-arn=arn:aws:acm:us-east-1:111111111111:certificate/c'
	--set ingress.events.host=events.abom.example --set 'networkPolicy.webFrom[1].ipBlock.cidr=10.1.0.0/24'
	--set-string 'ingress.events.annotations.alb\.ingress\.kubernetes\.io/certificate-arn=arn:aws:acm:us-east-1:111111111111:certificate/c'
	--set-string 'ingress.events.annotations.alb\.ingress\.kubernetes\.io/inbound-cidrs=192.30.252.0/22\,185.199.108.0/22')
helm lint "$chart" "${filled[@]}" >"$out" 2>&1 || { cat "$out"; note "the chart does not lint with $eks filled in"; }
# The monitoring stack's charts are vendored, so the chart lints and renders where nothing can be fetched.
listed=$(helm dependency list "$chart" 2>&1 | awk 'NR > 1 && NF {print $1, $NF}')
if [ -z "$listed" ] || grep -qv ' ok$' <<<"$listed"; then
	note "a dependency is not in charts/ at its version: $(paste -sd ';' - <<<"${listed:-none listed}")"
fi
# Neither chart depends on the other: ABOM's carries its monitoring stack alone, and the simulator's no chart at all.
depends=$(cut -d' ' -f1 <<<"$listed" | sort | paste -sd ' ' -)
[ "$depends" = "kube-prometheus-stack prometheus-postgres-exporter tempo" ] ||
	note "ABOM's chart depends on ${depends:-nothing}, not on its monitoring stack alone"
if helm show chart "$sim_chart" | has -E '^dependencies:' || [ -e "$sim_chart/charts" ]; then
	note "the simulator's chart depends on another chart"
fi
# An upgrade applies no CRD, so stress.sh and the docs apply the stack's from the chart first: helm show crds
# prints every one the vendored kube-prometheus-stack carries.
carried=$(tar -tzf "$chart"/charts/kube-prometheus-stack-*.tgz 2>/dev/null | grep -cE '^kube-prometheus-stack/charts/crds/crds/[^/]+[.]yaml$')
shown=$(helm show crds "$chart" 2>/dev/null | grep -cxF 'kind: CustomResourceDefinition')
if [ "$carried" = 0 ]; then
	note "the vendored kube-prometheus-stack carries no CRD for an upgrade to apply"
elif [ "$shown" != "$carried" ]; then
	note "helm show crds prints $shown CRDs, but the vendored kube-prometheus-stack carries $carried"
fi

# render name args... — the profile must render, and only the simulation profiles may read a simulated
# GitHub: anything else reaching a private destination, or trusting another authority, reads GitHub
# through a hole nobody asked for. Whatever reads it, the simulator is a release of its own, and nothing
# of it renders from ABOM's chart.
render() {
	local name=$1
	shift
	profiles=$((profiles + 1))
	helm template abom "$chart" -n abom "$@" >"$out" 2>&1 || { cat "$out"; note "the $name profile does not render"; }
	if [[ $name != simulation* ]] && grep -qE -- '--private=|ABOM_SIMULATED_WORLD|--worker-authority|/etc/abom/authority' "$out"; then
		note "the $name profile reads a simulated GitHub"
	fi
	! grep -qE '^ +app\.kubernetes\.io/name: "?abom-sim"?$|^  name: "?abom-sim"?$|(image: |-image=)"?abom-sim([:@"]|$)' "$out" ||
		note "the $name profile runs part of the simulator, which its own chart runs"
	# A trace leaves the cluster only for a collector somebody named; the release's own Tempo keeps it inside.
	if [ "$name" != tracing ] && grep -- '--trace-endpoint' "$out" | has -vF -- "--trace-endpoint=$tempo"; then
		note "the $name profile sends traces nobody asked for"
	fi
	# The chart expects no ServiceAccount to exist already: it renders each one a pod it renders runs as,
	# or the coordinator is told to give a Job or expect an identity of. A pod naming one it has not got
	# is never admitted.
	local accounts account
	accounts=$(awk '/^---/ {on=0} /^kind: ServiceAccount$/ {on=1} on && $1 == "name:" {print $2; on=0}' "$out")
	while read -r account; do
		grep -qFx -- "$account" <<<"$accounts" || note "the $name profile names the ServiceAccount $account, which it does not render"
	done < <(grep -oE -- '(serviceAccountName: |--[a-z-]*service-account=)[a-z0-9.-]+' "$out" | sed -E 's/^.*[ =]//' | sort -u)
}

# receiver name — the profile's entry for GitHub's deliveries routes the receiver alone, by its exact path.
receiver() {
	local entry
	entry=$(doc Ingress abom-events)
	if [ "$(grep -c -- '- path: ' <<<"$entry")" != 1 ] || ! grep -qF -- '- path: /api/events/github' <<<"$entry" ||
		! grep -qF 'pathType: Exact' <<<"$entry"; then
		note "the $1 profile's entry for GitHub's deliveries routes more than its receiver"
	fi
}

# refuse name want args... — the profile must fail to render, saying want.
refuse() {
	local name=$1 want=$2
	shift 2
	refusals=$((refusals + 1))
	if helm template abom "$chart" -n abom "$@" >"$out" 2>&1; then
		note "$name rendered, and the chart should refuse it"
	elif ! grep -qF -- "$want" "$out"; then
		cat "$out"
		note "$name was refused without saying \"$want\""
	fi
}

oidc=(--set signIn.mode=oidc --set signIn.issuer=https://issuer.example --set signIn.clientId=abom
	--set signIn.clientSecretName=abom-oidc --set signIn.redirectUrl=https://abom.example/auth/callback)

render default
! grep -qE -- '-cpu-limit=$' "$out" || note "a pool with no CPU limit set renders an empty one"
! grep -qF 'database-ca' "$out" || note "the default profile mounts a database authority nobody named"
# The coordinator mostly waits on Jobs and the store: a quarter of a core, uncapped for deriving reach. Its
# memory is requested at its limit, so the kubelet evicts analysis before it.
resources=$(doc Deployment abom-coordinator | awk '/^          resources:/ {on=1; next} on && !/^            / {exit} on')
read -r request_cpu limit_cpu request_memory limit_memory <<<"$(awk '/limits:/ {s = "limit"} /requests:/ {s = "request"}
	/cpu:/ {v[s "_cpu"] = $2} /memory:/ {v[s "_memory"] = $2}
	END {print v["request_cpu"], (v["limit_cpu"] == "" ? "none" : v["limit_cpu"]), v["request_memory"], v["limit_memory"]}' <<<"$resources")"
if [ "$request_cpu" != 250m ] || [ "$limit_cpu" != none ]; then
	note "the coordinator requests $request_cpu of CPU, limited to $limit_cpu; want a quarter of a core, uncapped"
fi
if [ -z "$limit_memory" ] || [ "$request_memory" != "$limit_memory" ]; then
	note "the coordinator requests $request_memory of memory, limited to $limit_memory; want it requested at its limit"
fi
# The monitoring stack is off unless asked for: nothing of it renders, from its charts or from this one.
! grep -qE '^# Source: codeql-abom/(charts/|templates/monitoring-stack.yaml)|name: abom-monitoring$' "$out" ||
	note "the default profile renders part of the monitoring stack"
# A worker's pod reaches DNS and its own pool's listener of the egress proxy, and nothing directly: a
# repository or an agent wrote what it reads. Each listener is reached from its own pool alone, admits
# the hosts that pool needs, and the coordinator tells the pool where it is.
policy() { awk -v name="$1" '/^---/ {on=0} $1 == "name:" && $2 == name {on=1} on' "$out"; }
listener() { awk -v name="$1" '/^---/ {on=0} /name: abom-egress-proxy$/ {on=1} on' "$out" | grep -A7 -- "- name: $1$"; }
for pool in discovery:3129:worker qlaas-test:3130:test-worker qlaas-run:3131:run-worker authoring:3128:authoring-worker; do
	IFS=: read -r name port flag <<<"$pool"
	! policy "abom-worker-$name" | grep -qF '0.0.0.0/0' || note "a $name pod reaches the internet other than through the proxy"
	policy "abom-worker-$name" | grep -qF "ports: [{port: $port, protocol: TCP}]" || note "a $name pod does not reach its listener"
	policy abom-egress-proxy | grep -A1 -F "abom.github.com/pool: $name}}}]" | grep -qF "ports: [{port: $port, protocol: TCP}]" ||
		note "$name pods do not reach their listener alone"
	grep -qF -- "--$flag-egress-proxy=http://abom-egress-proxy:$port" "$out" || note "the coordinator does not tell $name its proxy"
done
for allow in discovery:github.com qlaas-test:abom.s3.us-east-1.amazonaws.com authoring:.githubcopilot.com; do
	listener "${allow%%:*}" | grep -qF -- "${allow#*:}" || note "the ${allow%%:*} listener does not admit ${allow#*:}"
done
listener qlaas-test | grep -qF github.com && note "the qlaas-test listener admits a host only discovery needs"
listener authoring | grep -qF 'github.com,' && note "the authoring listener admits a host only discovery needs"
[ "$(policy abom-egress-proxy | grep -c 'from:')" = 5 ] || note "the egress proxy is reached from other than the pools and the coordinator"
for want in --authoring-agent-image=codeql-abom:dev-authoring \
	--ql-mcp=codeql-development-mcp-server --authoring-worker-service-account=abom-worker-authoring; do
	grep -qF -- "$want" "$out" || note "the coordinator is not told $want"
done
! grep -qE -- '--authoring-(concurrency|credits)=' "$out" || note "sessions' concurrency or credits are set with nothing asking"
# The lock every CodeQL invocation takes is made in the user's cache directory, beneath the
# read-only HOME unless it is moved onto the coordinator's scratch.
grep -qF '{name: XDG_CACHE_HOME, value: /tmp/cache}' "$out" || note "the coordinator's cache directory is on its read-only root"
# Every worker reaches out through the egress proxy alone, so it outranks them as the coordinator does:
# below them, a proxy rescheduled onto full nodes waits behind the workers it serves.
deployment() { awk -v name="$1" '/^---/ {on=0} /^kind: Deployment/ {kind=1} $1 == "name:" && $2 == name && kind {on=1; kind=0} on' "$out"; }
for name in abom-coordinator abom-egress-proxy; do
	deployment "$name" | grep -qF 'priorityClassName: abom-control' || note "$name does not outrank the workers"
done
# A container of the egress proxy, whole.
egress_container() { deployment abom-egress-proxy | awk -v name="$1" '/^        - name: / {inside = ($3 == name)} inside'; }
# The listener for sessions alone reads api.github.com, with authorities it signs as an identity of its
# own ServiceAccount, which its container alone mounts and the coordinator is told to expect. It
# publishes them beside its metrics, which the coordinator reaches. An authoring pod reaches no DNS, a
# way out the proxy never sees, and the coordinator watches which replicas are ready to pin sessions to.
[ "$(grep -c -- '--inspect=' "$out")" = 1 ] || note "something other than the listener for sessions reads a host"
for want in --inspect=api.github.com=/copilot_internal/ --identity-dir=/var/run/secrets/spiffe.io --metrics-addr=0.0.0.0:4128 \
	'{name: spiffe, mountPath: /var/run/secrets/spiffe.io, readOnly: true}'; do
	egress_container authoring | has -F -- "$want" || note "the listener for sessions does not render $want"
done
[ "$(deployment abom-egress-proxy | grep -c 'mountPath: /var/run/secrets/spiffe.io')" = 1 ] ||
	note "an identity is mounted in the egress proxy other than by the listener for sessions"
for want in 'replicas: 1' 'serviceAccountName: abom-egress-proxy' 'automountServiceAccountToken: false' \
	'fsGroup: 10001' \
	'csi: {driver: spiffe.csi.cert-manager.io, readOnly: true}'; do
	deployment abom-egress-proxy | has -F -- "$want" || note "the egress proxy does not render $want"
done
awk '/^---/ {on=0} /^kind: ServiceAccount/ {on=1} on' "$out" | grep -A4 -F 'name: abom-egress-proxy' |
	has -F 'automountServiceAccountToken: false' || note "the egress proxy has no ServiceAccount of its own"
policy abom-worker-svid | has -F 'name: abom-egress-proxy' || note "the listener for sessions may not ask for its identity"
grep -qF -- '--authoring-egress-service-account=abom-egress-proxy' "$out" ||
	note "the coordinator is not told the identity the listener for sessions signs as"
! policy abom-worker-authoring | has -F kube-dns || note "an authoring pod reaches DNS"
policy abom-worker-discovery | has -F kube-dns || note "a discovery pod reaches no DNS"
policy abom-egress-proxy | grep -A1 -F 'app.kubernetes.io/component: coordinator}}}]' | has -F 'ports: [{port: 4128, protocol: TCP}]' ||
	note "the coordinator cannot read the authorities the listener for sessions publishes"
grep -A1 -F 'resources: ["endpointslices"]' "$out" | has -F 'verbs: ["list", "watch"]' ||
	note "the coordinator may not watch which listeners for sessions are ready"
! grep -qF 'kind: PodDisruptionBudget' "$out" || note "a single egress proxy replica is given a disruption budget"
! grep -qE -- '--declare-file=|^  name: abom-declaration$' "$out" || note "the default profile declares accounts nobody named"
! grep -qE -- 'nodeSelector:|tolerations:|--worker-placement' "$out" || note "pods are placed with nothing asking"
# The coordinator watches the Jobs and pods it waits on: asking for each Job in turn spends the client's
# whole budget of requests at a hundred attempts, and a coordinator refused the watch will not start.
for resource in jobs pods; do
	grep -A1 -F "resources: [\"$resource\"]" "$out" | grep -qF '"watch"' || note "the coordinator may not watch the $resource it waits on"
done
render eks "${filled[@]}"
# The key's own region signs, which need not be the bucket's.
grep -qF 'name: AWS_REGION, value: "eu-west-1"' "$out" || note "decisions are not signed in the KMS key's own region"
# EKS Pod Identity hands a worker its credentials from the node's agent, inside the refused link-local range.
grep -qF '169.254.170.23/32' "$out" || note "on EKS a worker cannot reach the Pod Identity agent for its credentials"
grep -qF -- '--allow=github.com,abom-state.s3.us-east-1.amazonaws.com' "$out" || note "on EKS no listener admits the bucket"
grep -qF -- '--worker-no-proxy=169.254.170.23,fd00:ec2::23' "$out" || note "on EKS a worker reaches its credentials through the proxy"
# The runbook taints the analysis group, so a Job that does not tolerate it never schedules there.
grep -qF 'tolerations\":[{\"effect\":\"NoSchedule\",\"key\":\"abom.github.com/analysis\"' "$out" ||
	note "on EKS no Job tolerates the analysis group's taint"
# The interface stays inside the VPC, and GitHub, which cannot reach it there, delivers through an entry of its own.
doc Ingress abom | has -F 'alb.ingress.kubernetes.io/scheme: internal' || note "on EKS the interface is reached from beyond the VPC"
doc Ingress abom-events | has -F 'alb.ingress.kubernetes.io/scheme: internet-facing' || note "on EKS GitHub has no entry to deliver through"
doc Ingress abom-events | has -F 'alb.ingress.kubernetes.io/inbound-cidrs: 192.30.252.0/22,185.199.108.0/22' ||
	note "on EKS the entry for GitHub's deliveries admits addresses other than those named"
receiver eks
# No image trusts the authorities RDS signs with, so sslmode=verify-full needs the bundle mounted where
# the URL's sslrootcert names it.
render database-ca "${filled[@]}" --set database.caConfigMap=rds-ca
for want in '{name: database-ca, mountPath: /etc/abom/database-ca, readOnly: true}' 'configMap: {name: rds-ca}'; do
	deployment abom-coordinator | has -F -- "$want" || note "with database.caConfigMap the coordinator does not render $want"
done
# A tag can be pushed again, and a node an autoscaler adds pulls whatever it names now: pinned by
# digest, every pod and Job runs the bytes that were tested. The authoring image is another build, so
# it is named by its own digest rather than derived.
digest=sha256:$(printf '0%.0s' {1..64})
render digest "${filled[@]}" --set image.digest="$digest" --set workers.authoring.image="registry.example/agent@$digest"
for want in "image: 111111111111.dkr.ecr.us-east-1.amazonaws.com/codeql-abom:1.0.0@$digest" \
	"--worker-image=111111111111.dkr.ecr.us-east-1.amazonaws.com/codeql-abom:1.0.0@$digest" \
	"--authoring-agent-image=registry.example/agent@$digest"; do
	grep -qF -- "$want" "$out" || note "pinned by digest, the chart does not render $want"
done
refuse "a digest with an authoring image derived from it" "workers.authoring.image" "${filled[@]}" --set image.digest="$digest" \
	--set workers.authoring.image=
refuse "a digest beside an authoring image named by tag" "by its own digest" "${filled[@]}" --set image.digest="$digest" \
	--set workers.authoring.image=registry.example/agent:1
refuse "a digest that is not one" "digest" "${filled[@]}" --set image.digest=latest
# Numbers as a values file gives them: 0 lifts a Job's CPU cap, and a priority is written as an integer.
render numbers --set-json workers.discovery.cpuLimit=0 --set-json priority.control=2000000 \
	--set workers.attestor.memoryLimit=512Mi
for want in --worker-cpu-limit=0 'value: 2000000' --attestor-memory-limit=512Mi; do
	grep -qF -- "$want" "$out" || note "numeric values do not render $want"
done
# Each session is pinned to one replica's listener, so several replicas share the sessions.
render replicas --set egressProxy.replicas=2
deployment abom-egress-proxy | has -F 'replicas: 2' || note "the egress proxy does not run the replicas asked for"
# A drain takes one replica at a time, so it never takes every listener at once.
budget=$(awk '/^---/ {on=0} /^kind: PodDisruptionBudget/ {on=1} on' "$out")
for want in 'name: abom-egress-proxy' 'maxUnavailable: 1' \
	'matchLabels: {app.kubernetes.io/instance: abom, app.kubernetes.io/component: egress-proxy}'; do
	grep -qF -- "$want" <<<"$budget" || note "with two egress proxy replicas the disruption budget does not render $want"
done
# The listener for sessions publishes its authorities beside its metrics whether or not they are scraped.
render no-metrics --set metrics.enabled=false
[ "$(grep -c -- '--metrics-addr=' "$out")" = 1 ] || note "with metrics off a listener other than the one for sessions serves metrics"
egress_container authoring | has -F -- '--metrics-addr=0.0.0.0:4128' || note "with metrics off the listener for sessions publishes nothing"
grep -qF '{name: authoring-m, port: 4128, targetPort: 4128}' "$out" || note "with metrics off the listener for sessions has no port to publish on"
# Without a listener for sessions nothing reads api.github.com or holds an identity, and the coordinator
# expects none: every session is refused. The proxy still runs as its own ServiceAccount, which may ask
# for no identity.
render no-sessions-listener --set objectStore.endpoint=https://s3.store.svc --set-json 'egressProxy.allow.authoring=[]'
! deployment abom-egress-proxy | has -E -- '--inspect=|--identity-dir=|spiffe.csi.cert-manager.io' ||
	note "without a listener for sessions the egress proxy reads api.github.com or holds an identity"
! grep -qF -- '--authoring-egress-service-account=' "$out" || note "without a listener for sessions the coordinator expects one"
deployment abom-egress-proxy | has -F 'serviceAccountName: abom-egress-proxy' ||
	note "without a listener for sessions the egress proxy runs as another's ServiceAccount"
! policy abom-worker-svid | has -F 'name: abom-egress-proxy' ||
	note "without a listener for sessions the egress proxy may still ask for an identity"
deployment abom-egress-proxy | has -F -- '- name: discovery' || note "without a listener for sessions the other pools lose theirs"
# An install may name the accounts it owns, so its first start has something to crawl without anyone
# opening Settings. The coordinator reads them as `own` takes them, from a file only the chart writes.
render own --set-json 'own.orgs=["octo-org"]' --set-json 'own.includes=["Octo-Org/payments"]' \
	--set-json 'own.properties=[{"org":"octo-org","match":[{"name":"team","value":"payments"}]}]'
grep -qF -- '--declare-file=/etc/abom/declaration/abom.local.json' "$out" ||
	note "the own profile does not tell the coordinator where its declaration is"
deployment abom-coordinator | has -F '{name: declaration, mountPath: /etc/abom/declaration, readOnly: true}' ||
	note "the own profile does not mount its declaration read-only"
deployment abom-coordinator | has -F 'configMap: {name: abom-declaration}' ||
	note "the own profile mounts a declaration it does not render"
doc ConfigMap abom-declaration |
	has -xF '    {"own":{"includes":["Octo-Org/payments"],"orgs":["octo-org"],"properties":[{"match":[{"name":"team","value":"payments"}],"org":"octo-org"}],"users":[]}}' ||
	note "the own profile does not declare what its values name"
# Every Job is pulled as the coordinator is, or a tag pushed again runs old code in the Jobs.
render always --set image.pullPolicy=Always
grep -qF -- '--worker-image-pull-policy=Always' "$out" || note "Jobs are not pulled as the coordinator is"
render kind -f infra/tests/kind/values.yaml --set image.tag=dev-0123456789ab --set githubApp.secretName=abom-github-app
# An object store in the cluster is reached directly, and a pool with nothing else to reach has no listener.
grep -qF -- '--worker-no-proxy=s3.abom-deps' "$out" || note "on kind a worker reaches its object store through the proxy"
! grep -qF -- '--test-worker-egress-proxy=' "$out" || note "on kind the test pool, with nothing to reach, is given a proxy"
! policy abom-worker-qlaas-test | grep -qF 'port: 3130' || note "on kind the test pool reaches a listener it has not got"
# Without an endpoint of its own the store is S3, reached where the SDK addresses the bucket: at the
# bucket's own host, or at the region's where path-style addressing is asked for or the bucket's name
# cannot be a host label. Every listener admits that host, or no attestor reaches the store.
render path-style --set objectStore.pathStyle=true
listener discovery | grep -qF -- '--allow=github.com,s3.us-east-1.amazonaws.com' ||
	note "with path-style addressing the listeners do not admit the region's S3 host"
render dotted-bucket --set objectStore.bucket=abom.state --set objectStore.region=eu-west-1
listener qlaas-test | grep -qF -- '--allow=s3.eu-west-1.amazonaws.com' ||
	note "a bucket named with a dot is not admitted at the region's S3 host"
# Each partition reaches S3 under a domain of its own, as the SDK names it: a listener admitting the
# commercial one in China or a closed region admits nothing the attestors there reach.
for want in cn-north-1:amazonaws.com.cn us-gov-west-1:amazonaws.com us-iso-east-1:c2s.ic.gov \
	us-isob-east-1:sc2s.sgov.gov eu-isoe-west-1:cloud.adc-e.uk us-isof-south-1:csp.hci.ic.gov; do
	region=${want%%:*} domain=${want#*:}
	render "$region" --set objectStore.region="$region"
	listener qlaas-test | grep -qE -- "--allow=abom[.]s3[.]${region}[.]${domain//./[.]}\$" ||
		note "in $region the listeners do not admit the bucket under $domain"
done
# A store at an endpoint of its own, and pools with nothing else to reach, need no proxy: a Deployment
# without a container and a Service without a port are what Kubernetes refuses.
render private --set objectStore.endpoint=https://s3.store.svc \
	--set-json 'egressProxy.allow={"discovery":[],"qlaasTest":[],"qlaasRun":[],"authoring":[]}'
! grep -qF 'name: abom-egress-proxy' "$out" || note "the private profile renders an egress proxy with no listener"
! grep -qE -- '-egress-proxy=|--authoring-egress-service-account=' "$out" || note "the private profile tells a pool of a listener it has not got"
# A node group set aside for analysis is tainted, so every Job tolerates it, and the control plane
# keeps to its own.
render placement --set 'placement.control.nodeSelector.abom\.github\.com/nodes=system' \
	--set 'placement.control.tolerations[0].key=CriticalAddonsOnly' --set 'placement.control.tolerations[0].operator=Exists' \
	--set 'placement.workers.nodeSelector.abom\.github\.com/nodes=analysis' \
	--set 'placement.workers.tolerations[0].key=abom.github.com/analysis' \
	--set 'placement.workers.tolerations[0].operator=Exists' --set 'placement.workers.tolerations[0].effect=NoSchedule'
for name in abom-coordinator abom-egress-proxy; do
	deployment "$name" | grep -A1 -F 'nodeSelector:' | grep -qF 'abom.github.com/nodes: system' ||
		note "$name is not kept to the control plane's nodes"
	deployment "$name" | grep -A1 -F 'tolerations:' | grep -qF 'key: CriticalAddonsOnly' ||
		note "$name does not tolerate the control plane's nodes"
done
grep -qF -- '"--worker-placement={\"nodeSelector\":{\"abom.github.com/nodes\":\"analysis\"},\"tolerations\":[{\"effect\":\"NoSchedule\",\"key\":\"abom.github.com/analysis\",\"operator\":\"Exists\"}]}"' "$out" ||
	note "the coordinator is not told where Jobs run"
render sessions --set workers.authoring.concurrency=2 --set-json workers.authoring.credits=0 \
	--set workers.authoring.image=registry.example/agent:1
for want in --authoring-concurrency=2 --authoring-credits=0 --authoring-agent-image=registry.example/agent:1; do
	grep -qF -- "$want" "$out" || note "the sessions profile does not render $want"
done
# A simulated GitHub is read as GitHub is: every listener that reaches GitHub reaches it, at its
# private address alone, and no other does; the coordinator and every worker trust its authority, and
# the coordinator refuses any other world.
simulation=(-f infra/tests/kind/values.yaml -f infra/tests/kind/simulator/values.yaml --set image.tag=dev-0123456789ab
	--set githubApp.secretName=abom-github-app --set simulation.world=w-0123456789ab)
render simulation "${simulation[@]}"
for pool in discovery qlaas-run; do
	listener "$pool" | grep -qF -- '--private=abom-sim.abom-sim.svc:443' || note "the $pool listener does not reach the simulated GitHub"
done
for pool in qlaas-test authoring; do
	! listener "$pool" | grep -qF -- '--private=' || note "the $pool listener reaches the simulated GitHub, which it never reads"
done
for want in '{name: ABOM_SIMULATED_WORLD, value: "w-0123456789ab"}' \
	'{name: GITHUB_API_URL, value: "https://abom-sim.abom-sim.svc/api/v3"}' \
	'{name: SSL_CERT_DIR, value: /etc/ssl/certs:/etc/abom/authority}' '{name: GIT_SSL_CAINFO, value: /etc/abom/authority/ca.crt}' \
	'--worker-authority=abom-sim-ca' '{name: authority, mountPath: /etc/abom/authority, readOnly: true}' \
	'configMap: {name: abom-sim-ca}'; do
	grep -qF -- "$want" "$out" || note "the simulation profile does not render $want"
done
policy abom-egress-proxy | grep -A1 -F 'kubernetes.io/metadata.name: abom-sim}' | grep -qF 'ports: [{port: 8443, protocol: TCP}]' ||
	note "the egress proxy cannot reach the simulated GitHub's pods"
# The coordinator alone traces, to the collector named; each listener serves what it did on a port of
# its own, which what scrapes the coordinator alone may reach.
render tracing --set tracing.endpoint=http://tempo.monitoring.svc:4318 --set 'networkPolicy.scrapeFrom[0].namespaceSelector.matchLabels.name=monitoring'
for want in --trace-endpoint=http://tempo.monitoring.svc:4318 --trace-slow=30m --trace-ratio=0.01 \
	--metrics-addr=0.0.0.0:4129 '{name: discovery-m, containerPort: 4129}'; do
	grep -qF -- "$want" "$out" || note "the tracing profile does not render $want"
done
[ "$(grep -c -- '--trace-endpoint' "$out")" = 1 ] || note "something besides the coordinator sends traces"
policy abom-egress-proxy | grep -A3 -F 'name: monitoring' | grep -qF 'ports: [{port: 4129, protocol: TCP}]' ||
	note "what scrapes the coordinator cannot read a listener's metrics"
# Only where the Prometheus Operator is installed: the coordinator and every listener are scraped, and
# whether analysis keeps up with changes is recorded and alerted on against the objective set.
render monitoring --api-versions monitoring.coreos.com/v1 --set metrics.lagObjectiveSeconds=900
for want in '{port: probes, path: /metrics' '{port: discovery-m, path: /metrics' 'record: abom:changes_backlog_slope:rate30m' \
	'alert: ABOMChangesOutpaceAnalysis' 'abom:change_lag_seconds:p95_30m{namespace="abom", service="abom"} > 900'; do
	grep -qF -- "$want" "$out" || note "the monitoring profile does not render $want"
done
# Each release's rules read its own coordinator's series, by namespace and Service, and what they record
# keeps which release it was, so releases sharing a Prometheus neither hide one another's silence nor
# write the same series.
rules=$(awk '/^kind: PrometheusRule/ {on=1} /^---/ {on=0} on' "$out" | grep -E '^ +expr:')
unscoped=$(grep -oE 'abom[_:][a-z0-9_:]+(\{[^}]*\})?' <<<"$rules" | grep -vF '{namespace="abom", service="abom"' | sort -u)
[ -z "$unscoped" ] || note "the monitoring rules read $(echo "$unscoped" | tr '\n' ' ')from every release"
! grep -oE '\b(by|on) \([^)]*\)' <<<"$rules" | grep -vqF '(namespace, service' ||
	note "a monitoring rule aggregates or joins releases together"
! grep -qE '\b(sum|min|max) ?\(' <<<"$rules" || note "a monitoring rule aggregates releases together"
# The release's own monitoring stack. Its Prometheus selects ABOM's monitor and rules by the release's label,
# the coordinator traces to its Tempo, and its Prometheus alone reads the probe port. Every image it runs is
# pinned by digest, every pod but its install hooks ranks between the coordinator and analysis, and its
# NetworkPolicy selects the stack's pods by name, never the namespace ABOM's own pods share.
stack=(--api-versions monitoring.coreos.com/v1 --set monitoring.enabled=true
	--set kube-prometheus-stack.grafana.admin.existingSecret=abom-grafana-admin --set prometheus-postgres-exporter.enabled=true
	--set prometheus-postgres-exporter.config.datasourceSecret.name=abom-postgres-exporter)
# monitored name — the profile runs the release's stack, wired to ABOM as above.
monitored() {
	local name=$1 unpinned unranked readers dashboard dashboards wide grafana
	unpinned=$(grep -E '^ +image:|--prometheus-config-reloader=' "$out" | grep -vF 'image: codeql-abom:' |
		grep -vE '@sha256:[0-9a-f]{64}"?$')
	[ -z "$unpinned" ] || note "the $name profile runs images not pinned by digest: $(tr -s ' ' <<<"$unpinned" | paste -sd ';' -)"
	for object in ServiceMonitor:abom PrometheusRule:abom-coverage ServiceMonitor:monitoring-postgres-exporter; do
		doc "${object%%:*}" "${object#*:}" | has -xF '    release: abom' ||
			note "the $name profile's ${object%%:*} ${object#*:} is not labelled for the release's Prometheus"
	done
	# Read whole: grep stopping at the first match ends the pipe while a large document is still written.
	dashboards=$(doc ConfigMap abom-dashboards)
	grep -qxF '    grafana_dashboard: "1"' <<<"$dashboards" || note "the $name profile's dashboards are not labelled for Grafana"
	for dashboard in "$chart"/dashboards/*.json; do
		grep -qxF "  $(basename "$dashboard"): |" <<<"$dashboards" ||
			note "the $name profile's dashboards leave out $(basename "$dashboard")"
	done
	grep -qF -- "--trace-endpoint=$tempo" "$out" || note "the $name profile's coordinator does not trace to the release's Tempo"
	doc NetworkPolicy abom-coordinator | has -F '{app.kubernetes.io/name: prometheus, operator.prometheus.io/name: monitoring-prometheus}' ||
		note "the $name profile's Prometheus cannot read the coordinator's probe port"
	doc PriorityClass abom-monitoring | has -xF 'value: 50000' || note "the $name profile does not rank the stack between the coordinator and analysis"
	unranked=$(awk 'function flush() { if (source ~ /^codeql-abom\/charts\// && k ~ /^(Deployment|StatefulSet|DaemonSet|Prometheus)$/ && !ranked) print n; source = k = n = ""; ranked = 0 }
		/^---/ {flush(); next} /^# Source: / {source = $3} /^kind: / {k = $2} /^  name: / && n == "" {n = $2}
		/priorityClassName: abom-monitoring$/ {ranked = 1} END {flush()}' "$out")
	[ -z "$unranked" ] || note "the $name profile runs $(paste -sd ' ' - <<<"$unranked") at another priority than the stack's"
	doc NetworkPolicy abom-monitoring | has -F 'matchExpressions: [{key: app.kubernetes.io/name, operator: In, values: ["prometheus",' ||
		note "the $name profile's NetworkPolicy does not select the stack's pods by name"
	! doc NetworkPolicy abom-monitoring | has -F 'podSelector: {}' || note "the $name profile's NetworkPolicy selects every pod in ABOM's namespace"
	for want in 'app.kubernetes.io/component: coordinator}}}]' 'ports: [{port: 4318, protocol: TCP}]' '- ports: [{port: 10250, protocol: TCP}]'; do
		doc NetworkPolicy abom-monitoring | has -F -- "$want" || note "the $name profile's NetworkPolicy does not admit $want"
	done
	[ "$(doc NetworkPolicy abom-monitoring | grep -c -- '- ')" = 3 ] || note "the $name profile's NetworkPolicy admits more than the stack, traces and the webhook"
	# The operator writes Prometheus's configuration into a Secret, and its hook makes the webhook's certificate:
	# nothing else of the stack reads one, since a role that lists Secrets reads ABOM's database credential too.
	readers=$(awk 'function flush() { if (k ~ /^(Cluster)?Role$/ && secrets) print n; k = n = ""; secrets = 0 }
		/^---/ {flush(); next} /^kind: / {k = $2} /^  name: / && n == "" {n = $2} /(- |")secrets("|$)/ {secrets = 1} END {flush()}' "$out" |
		grep -vxE 'monitoring-operator|monitoring-admission|abom-coordinator')
	[ -z "$readers" ] || note "the $name profile lets $(paste -sd ' ' - <<<"$readers") read Secrets"
	# Grafana reads the ConfigMaps of the release's namespace through a Role, and both its sidecars search there
	# alone: no other chart brings it a dashboard.
	wide=$(awk 'function flush() { if (k ~ /^ClusterRole(Binding)?$/ && text ~ /grafana/) print n; text = k = n = "" }
		/^---/ {flush(); next} {text = text $0 "\n"} /^kind: / {k = $2} /^  name: / && n == "" {n = $2} END {flush()}' "$out")
	[ -z "$wide" ] || note "the $name profile lets Grafana read beyond the release's namespace, through $(paste -sd ' ' - <<<"$wide")"
	doc Role abom-monitoring-grafana | has -xF '  - {apiGroups: [""], resources: [configmaps], verbs: [get, list, watch]}' ||
		note "the $name profile's Grafana cannot read the ConfigMaps of the release's namespace"
	[ "$(doc Role abom-monitoring-grafana | grep -c '^  - ')" = 1 ] || note "the $name profile's Grafana reads more than ConfigMaps"
	doc RoleBinding abom-monitoring-grafana | has -F '{kind: ServiceAccount, name: monitoring-grafana, namespace: abom}' ||
		note "the $name profile's Grafana is not bound to its Role"
	grafana=$(doc Deployment monitoring-grafana)
	if [ "$(grep -c -- '- name: NAMESPACE$' <<<"$grafana")" != 2 ] ||
		[ "$(grep -A1 -- '- name: NAMESPACE$' <<<"$grafana" | grep -cxE ' +value: "abom"')" != 2 ]; then
		note "the $name profile's Grafana sidecars do not both search the release's namespace alone"
	fi
}
render stack "${stack[@]}"
monitored stack
# Production's: no node exporter, which the restricted namespace the docs give ABOM refuses, Alertmanager off
# with the rules still loaded, nobody in Grafana without signing in, and no admin API on Prometheus.
! doc DaemonSet monitoring-node-exporter | has . || note "the stack profile runs a node exporter, which ABOM's namespace refuses"
! doc Alertmanager monitoring-alertmanager | has . || note "the stack profile runs an Alertmanager"
doc Prometheus monitoring-prometheus | has -xF '  enableAdminAPI: false' || note "the stack profile's Prometheus serves its admin API"
doc ConfigMap monitoring-grafana | grep -A1 -xF '    [auth.anonymous]' | has -xF '    enabled = false' ||
	note "the stack profile's Grafana admits anonymous viewers"
# Node exporter where you turn it on, in the namespace you name for it, ranked and pinned as the rest of the stack.
render node-exporter "${stack[@]}" --set kube-prometheus-stack.nodeExporter.enabled=true \
	--set kube-prometheus-stack.prometheus-node-exporter.namespaceOverride=abom-nodes
monitored node-exporter
for object in DaemonSet:monitoring-node-exporter ServiceMonitor:monitoring-node-exporter; do
	doc "${object%%:*}" "${object#*:}" | has -xF '  namespace: abom-nodes' ||
		note "the node-exporter profile's ${object%%:*} is not in the namespace namespaceOverride names"
done
# As a stress run measures with it, and still no node exporter: every kind node is a container reading the whole
# VM's /proc, so each would report the machine, where the kubelet's cAdvisor reads each node's own cgroup.
kind_monitoring=(-f infra/tests/kind/values.yaml -f infra/tests/kind/monitoring/values.yaml)
helm lint "$chart" "${kind_monitoring[@]}" >"$out" 2>&1 || { cat "$out"; note "the chart does not lint with kind's monitoring"; }
render kind-monitoring "${kind_monitoring[@]}" --set image.tag=dev-0123456789ab --set githubApp.secretName=abom-github-app \
	--api-versions monitoring.coreos.com/v1
monitored kind-monitoring
! doc DaemonSet monitoring-node-exporter | has . || note "on kind a node exporter reports the whole VM as each node"
github=(--set signIn.mode=github --set signIn.clientSecretName=abom-github-signin
	--set signIn.redirectUrl=https://abom.example/auth/callback --set 'signIn.roleMap=acme/abom-operators=operator\,acme:owners=admin'
	--set githubApp.secretName=abom-github-app --set homeApp.secretName=abom-home-app)
render github "${github[@]}" --set ingress.enabled=true --set ingress.host=abom.example \
	--set 'networkPolicy.webFrom[0].ipBlock.cidr=10.0.0.0/16' --set signIn.idle=20m
for want in --auth=github --github-role-map=acme/abom-operators=operator,acme:owners=admin ABOM_GITHUB_CLIENT_SECRET \
	--home-app-dir=/run/abom/github-app-home --session-idle=20m \
	--addr=0.0.0.0:8080; do
	grep -qF -- "$want" "$out" || note "the github profile does not render $want"
done
# Every container ABOM runs, the App's init containers too, writes only to the volumes it mounts.
[ "$(grep -c 'readOnlyRootFilesystem: true' "$out")" = "$(grep -c 'allowPrivilegeEscalation: false' "$out")" ] ||
	note "a container of the github profile has a writable root filesystem"
# A pod is told of no Service it was not given: the injected environment names every Service in the namespace.
[ "$(grep -c 'enableServiceLinks: false' "$out")" = "$(grep -c '^  template:$' "$out")" ] ||
	note "a pod of the github profile is given the namespace's Services in its environment"
render oidc "${oidc[@]}" --set ingress.enabled=true --set ingress.host=abom.example \
	--set 'networkPolicy.webFrom[0].ipBlock.cidr=10.0.0.0/16' \
	--set homeApp.secretName=abom-home-app --set decisions.kmsKey=arn:aws:kms:us-east-1:111111111111:key/k

web=(--set 'networkPolicy.webFrom[0].ipBlock.cidr=10.0.0.0/16')
events=(--set ingress.events.enabled=true --set ingress.events.host=events.abom.example)
render events "${oidc[@]}" "${web[@]}" "${events[@]}" --set ingress.enabled=true --set ingress.host=abom.example \
	--set ingress.className=alb --set githubApp.secretName=abom-github-app
receiver events
doc Ingress abom-events | has -F 'host: events.abom.example' || note "the entry for GitHub's deliveries is not on its own host"
doc Ingress abom-events | has -F 'ingressClassName: alb' || note "the entry for GitHub's deliveries is not of the interface's class by default"
doc Ingress abom | has -F 'host: abom.example' || note "the interface's entry is lost beside the one for GitHub's deliveries"
# GitHub's entry needs none for the interface beside it: people may reach that by a port-forward.
render events-alone "${oidc[@]}" "${web[@]}" "${events[@]}" --set homeApp.secretName=abom-home-app
receiver events-alone
! doc Ingress abom | has . || note "an entry for GitHub's deliveries alone renders one for the interface too"
refuse "the EKS overlay with its placeholders left in" "does not match pattern '^[^<>]*\$'" -f "$eks"
refuse "a value the chart has no use for" "additional properties 'image' not allowed" --set workers.qlaasTest.image=agent:1
refuse "an ingress without sign-in" "set signIn.mode to oidc or github" "${web[@]}" --set ingress.enabled=true --set ingress.host=abom.example
refuse "GitHub sign-in that grants nobody a role" "signIn.roleMap is required for github" "${github[@]}" --set signIn.roleMap=
# The home App keeps the client secret it was created with in its own Secret, which the pod mounts as its
# directory; a Secret of its own is for one generated later, and named, it wins.
render github-kept "${github[@]}" --set signIn.clientSecretName=
! grep -qF ABOM_GITHUB_CLIENT_SECRET "$out" || note "GitHub sign-in names a client secret Secret nobody gave it"
grep -qF -- --home-app-dir=/run/abom/github-app-home "$out" ||
	note "GitHub sign-in without a client secret Secret does not read the home App's directory"
refuse "GitHub sign-in without the home App" "homeApp.secretName is required for github" "${github[@]}" \
	--set homeApp.secretName=
refuse "GitHub sign-in granting every member of an organization" "acme=viewer names no team" "${github[@]}" \
	--set 'signIn.roleMap=acme=viewer'
refuse "GitHub sign-in granting by two organizations' teams" "names more than one organization" "${github[@]}" \
	--set 'signIn.roleMap=acme/abom-viewers=viewer\,other/abom-admins=admin'
refuse "an idle limit that is no duration" "/signIn/idle" "${github[@]}" --set signIn.idle=soon
refuse "a role refresh that never comes" "/signIn/roleRefresh" "${github[@]}" --set signIn.roleRefresh=0s
refuse "an ingress on another host than sign-in returns to" "is not the host of signIn.redirectUrl" "${oidc[@]}" \
	"${web[@]}" --set ingress.enabled=true --set ingress.host=other.example
refuse "an ingress the network policy admits nothing to" "needs networkPolicy.webFrom" "${oidc[@]}" \
	--set ingress.enabled=true --set ingress.host=abom.example
# Without sign-in the coordinator listens on loopback alone, so an entry would reach nothing.
refuse "an entry for GitHub's deliveries without sign-in" "ingress.events reaches the coordinator from beyond a port-forward" \
	"${web[@]}" "${events[@]}" --set githubApp.secretName=abom-github-app
refuse "an entry for GitHub's deliveries no App can verify" "only an App's webhook secret verifies" "${oidc[@]}" \
	"${web[@]}" "${events[@]}"
refuse "an entry for GitHub's deliveries on no host" "ingress.events.host is required" "${oidc[@]}" "${web[@]}" \
	--set ingress.events.enabled=true --set githubApp.secretName=abom-github-app
refuse "an entry for GitHub's deliveries the network policy admits nothing to" "needs networkPolicy.webFrom" \
	"${oidc[@]}" "${events[@]}" --set githubApp.secretName=abom-github-app
refuse "an entry for GitHub's deliveries routing more than its receiver" "additional properties 'paths' not allowed" \
	--set-json 'ingress.events.paths=["/"]'
refuse "a cluster too old for the attestor's native sidecar" "need Kubernetes 1.29 or later" --kube-version 1.28.0
refuse "a listener admitting a URL rather than a host" "does not match pattern" --set 'egressProxy.allow.discovery[0]=https://github.com'
refuse "a listener for a pool the chart has not got" "additional properties 'other' not allowed" --set 'egressProxy.allow.other[0]=github.com'
refuse "a credit limit that is not a number" "does not match pattern" --set-string workers.authoring.credits=lots
refuse "a declaration under a name own does not take" "additional properties 'org' not allowed" --set-json 'own.org=["octo-org"]'
refuse "a property term under a name own does not take" "additional properties 'values' not allowed" \
	--set-json 'own.orgs=["octo-org"]' --set-json 'own.properties=[{"org":"octo-org","match":[{"name":"team","values":"payments"}]}]'
# serve reads the file before it asks whether anything is declared, so one it refuses stops every start.
refuse "an include under an account own does not name" "include other/payments names other, which was not declared as an organization or user" \
	--set-json 'own.orgs=["octo-org"]' --set-json 'own.includes=["other/payments"]'
refuse "an include under no account at all" "include octo-org/payments names octo-org, which was not declared as an organization or user" \
	--set-json 'own.includes=["octo-org/payments"]'
refuse "an include naming no repository" '"octo-org" does not name owner/repo' \
	--set-json 'own.orgs=["octo-org"]' --set-json 'own.includes=["octo-org"]'
refuse "a property scope on a user" "a property scope names octocat, which was not declared as an organization" \
	--set-json 'own.orgs=["octo-org"]' --set-json 'own.users=["octocat"]' \
	--set-json 'own.properties=[{"org":"octocat","match":[{"name":"team","value":"payments"}]}]'
refuse "a toleration the scheduler would not read" "additional properties 'keys' not allowed" \
	--set 'placement.workers.tolerations[0].keys=abom.github.com/analysis'
refuse "a simulation naming no world" "simulation.world is required" "${simulation[@]}" --set simulation.world=
refuse "a simulation naming something other than a world" "does not match pattern" "${simulation[@]}" \
	--set simulation.world=github
refuse "a simulation read in the clear" "simulation.apiUrl must be https" "${simulation[@]}" \
	--set simulation.apiUrl=http://abom-sim.abom-sim.svc/api/v3
refuse "a simulation whose authority nobody is given" "simulation.caConfigMap is required" "${simulation[@]}" \
	--set simulation.caConfigMap=
refuse "a simulation in ABOM's own namespace" "abom-sim's chart runs it in a namespace of its own" "${simulation[@]}" \
	--set simulation.namespace=abom
refuse "a share of changes traced above all of them" "maximum: got 2, want 1" --set tracing.ratio=2
refuse "a collector named without a scheme" "does not match pattern" --set tracing.endpoint=tempo:4318
refuse "a collector read in the clear beyond the cluster" "does not match pattern" --set tracing.endpoint=http://tempo.example:4318
refuse "a lag objective no analysis could meet" "minimum: got 5, want 60" --set metrics.lagObjectiveSeconds=5
refuse "an egress proxy with no replica" "minimum: got 0, want 1" --set egressProxy.replicas=0
refuse "a chart of the monitoring stack without the rest of it" "monitoring.enabled is off, so tempo cannot run" \
	--set tempo.enabled=true
refuse "Grafana that nobody signs in to" "kube-prometheus-stack.grafana.admin.existingSecret is required" \
	--set monitoring.enabled=true
refuse "PostgreSQL's exporter without a credential of its own" "prometheus-postgres-exporter.config.datasourceSecret.name is required" \
	"${stack[@]}" --set prometheus-postgres-exporter.config.datasourceSecret.name=
refuse "PostgreSQL's exporter reading as ABOM" "names database.secretName, ABOM's own credential" \
	"${stack[@]}" --set prometheus-postgres-exporter.config.datasourceSecret.name=abom-database
refuse "a pod of the stack ranked apart from it" "but this release runs its monitoring stack at abom-monitoring" \
	"${stack[@]}" --set kube-prometheus-stack.grafana.priorityClassName=system-cluster-critical

# abom-sim's own chart, for tests alone. It reads the Secrets and the authority the harness makes and keeps, and
# gives each value to the flag of serve that reads it.
# sim_render name args... — the simulator's chart must render the profile, and nothing of ABOM's.
sim_render() {
	local name=$1
	shift
	profiles=$((profiles + 1))
	helm template abom-sim "$sim_chart" -n abom-sim "$@" >"$simout" 2>&1 || { cat "$simout"; note "the simulator's $name profile does not render"; }
	! grep -qE '^ +app\.kubernetes\.io/name: "?codeql-abom"?$|(image: |-image=)"?codeql-abom([:@"]|$)' "$simout" ||
		note "the simulator's $name profile runs part of ABOM, which its own chart runs"
}
# sim_refuse name want args... — the simulator's chart must refuse the profile, saying want.
sim_refuse() {
	local name=$1 want=$2
	shift 2
	refusals=$((refusals + 1))
	if helm template abom-sim "$sim_chart" -n abom-sim "$@" >"$simout" 2>&1; then
		note "$name rendered, and the simulator's chart should refuse it"
	elif ! grep -qF -- "$want" "$simout"; then
		cat "$simout"
		note "$name was refused without saying \"$want\""
	fi
}
# served name flag... — the simulator's profile runs serve with these flags, besides where it listens and what it
# reads, and with no other.
served() {
	local name=$1 ran want
	shift
	ran=$(doc Deployment abom-sim "$simout" | sed -nE 's/^ +- (--[a-z-]+=.*)$/\1/p' | sort)
	want=$(printf '%s\n' --addr=0.0.0.0:8443 --control-addr=0.0.0.0:9443 --data=/data --tls=/etc/abom-sim/tls "$@" | sort)
	[ "$ran" = "$want" ] || note "the simulator's $name profile runs serve with $(paste -sd ' ' - <<<"$ran")"
}
profile=infra/tests/kind/profiles/ten-organizations.json
digest=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
# As stress.sh installs it: every value set, and a seed beyond what a float holds, given as a string.
stressed=(--set image.tag=dev-0123456789ab --set-string world.seed=18446744073709551615 --set world.repos=2000
	--set-file "world.profile=$profile" --set world.startAt=w-0123456789ab@2026-01-02T03:04:05.123456789Z
	--set-string relay.channel=0123456789abcdef0123456789abcdef --set latency=100ms --set limits=off
	--set-json deliveries.lost=0.05 --set deliveries.delayedUpTo=30s --set-string "tlsDigest=$digest"
	--set 'placement.nodeSelector.abom\.github\.com/nodes=system')
helm lint "$sim_chart" >"$simout" 2>&1 || { cat "$simout"; note "the simulator's chart does not lint with its defaults"; }
helm lint "$sim_chart" "${stressed[@]}" >"$simout" 2>&1 || { cat "$simout"; note "the simulator's chart does not lint as stress.sh installs it"; }
sim_render sim-default
served sim-default --seed=1 --repos=200 --pool=/opt/abom-sim/pool --latency=0s --limits=enterprise
# Nothing asked for: no profile, no placement, and no ServiceMonitor where the Prometheus Operator's CRDs are not.
! grep -qE '^kind: (ConfigMap|ServiceMonitor)$|nodeSelector:|tolerations:|abom\.github\.com/(tls|profile):' "$simout" ||
	note "the simulator's default profile renders what nothing asked for"
# It stands in for GitHub, which no analysis Job can push off a node.
doc PriorityClass abom-sim "$simout" | has -xF 'value: 100000' || note "the simulator does not rank with ABOM's coordinator"
doc Deployment abom-sim "$simout" | has -xF '      priorityClassName: abom-sim' || note "the simulator does not run at its own priority"
sim_render sim-stress --api-versions monitoring.coreos.com/v1 "${stressed[@]}"
served sim-stress --seed=18446744073709551615 --repos=2000 --pool=/opt/abom-sim/pool \
	--profile=/etc/abom-sim/profile/profile.json --start-at=w-0123456789ab@2026-01-02T03:04:05.123456789Z \
	--latency=100ms --limits=off --relay-channel=0123456789abcdef0123456789abcdef --deliveries-lost=0.05 \
	--deliveries-delayed-up-to=30s
simulator=$(doc Deployment abom-sim "$simout")
[ "$(grep -cxF '          image: abom-sim:dev-0123456789ab' <<<"$simulator")" = 2 ] ||
	note "the simulator's key and server do not both run the image stress.sh built"
# A new certificate or profile rolls the simulator, which reads both as it starts.
for want in "abom.github.com/tls: \"$digest\"" 'abom.github.com/nodes: system' '{name: profile, configMap: {name: abom-sim-profile}}'; do
	grep -qF -- "$want" <<<"$simulator" || note "the simulator's sim-stress profile does not render $want"
done
grep -qE 'abom\.github\.com/profile: "[0-9a-f]{64}"' <<<"$simulator" || note "a new profile does not roll the simulator"
[ "$(doc ConfigMap abom-sim-profile "$simout" | sed -n '/^  profile.json: |-$/,$p' | sed '1d; s/^    //')" = "$(cat "$profile")" ] ||
	note "the simulator is not given $profile as it is"
monitor=$(doc ServiceMonitor abom-sim "$simout")
for want in 'port: control' 'path: /_sim/metrics' 'ca: {configMap: {name: abom-sim-ca, key: ca.crt}}' 'serverName: abom-sim.abom-sim.svc'; do
	grep -qF -- "$want" <<<"$monitor" || note "the simulator's ServiceMonitor does not read its controls with $want"
done
sim_render sim-unranked --set priority.create=false
! grep -qE '^kind: PriorityClass$|priorityClassName:' "$simout" || note "the simulator takes a priority where your administrators assign them"
sim_refuse "the simulator in ABOM's namespace" "the simulator runs in a namespace of its own" -n abom
sim_refuse "deliveries lost with no relay to lose them from" "apply to deliveries on relay.channel" --set-json deliveries.lost=0.1
sim_refuse "deliveries held back with no relay to hold them on" "apply to deliveries on relay.channel" \
	--set deliveries.delayedUpTo=30s
sim_refuse "rate limits serve does not know" "value must be one of 'enterprise', 'off'" --set limits=none
sim_refuse "a share of deliveries lost above all of them" "maximum: got 2, want 1" "${stressed[@]}" --set-json deliveries.lost=2
sim_refuse "a clock carried over from no world" "does not match pattern" --set world.startAt=yesterday
sim_refuse "a seed that is not a number" "does not match pattern" --set-string world.seed=one
sim_refuse "a value the simulator's chart has no use for" "additional properties 'replicas' not allowed" --set replicas=2

# Where the two releases meet, each chart's values name the other, and the two must agree. ABOM's egress proxy
# reaches the simulator's pod, by the labels and on the port the simulator's chart gives it, at the Service the
# simulator's certificate names. The simulator admits ABOM's coordinator and egress proxy to GitHub's surface, and
# the coordinator and ABOM's Prometheus, never a worker, to its controls. Its ServiceMonitor carries the label
# ABOM's Prometheus selects monitors by, in every namespace.
# labels indent — the labels under the first "labels:" so indented in the object on stdin, as key=value lines.
labels() {
	local indent
	indent=$(printf '%*s' "$1" '')
	awk -v head="${indent}labels:" -v item="${indent}  " '$0 == head && !seen {on = seen = 1; next} on && index($0, item) != 1 {on = 0} on' |
		sed -E 's/^ +//; s/"//g; s/: /=/' | sort
}
# pairs — the flow mapping on stdin, such as a selector's matchLabels, as key=value lines.
pairs() { tr -d ' "{}' | tr ',' '\n' | sed -n 's/:/=/p' | sort; }
# within a b — whether a names a label, and b names each one a does: a selector a selects a pod labelled b.
within() { [ -n "$1" ] && ! grep -qvxF -f <(printf '%s\n' "$2") <<<"$1"; }
render simulation-monitored "${simulation[@]}" -f infra/tests/kind/monitoring/values.yaml --api-versions monitoring.coreos.com/v1
sim_render sim-beside-abom --api-versions monitoring.coreos.com/v1 "${stressed[@]}"
simulator=$(doc Deployment abom-sim "$simout")
reach=$(doc NetworkPolicy abom-egress-proxy | grep -A1 -E 'to: \[\{namespaceSelector: \{matchLabels: \{kubernetes\.io/metadata\.name: ')
if [ "$(sed -nE 's/.*metadata\.name: ([a-z0-9-]+)\}.*/\1/p' <<<"$reach")" != abom-sim ] ||
	! within "$(sed -nE 's/.*podSelector: \{matchLabels: (\{[^}]*\})\}.*/\1/p' <<<"$reach" | pairs)" "$(labels 6 <<<"$simulator")"; then
	note "ABOM's egress proxy does not reach the simulator's pod"
fi
[ "$(sed -nE 's/.*ports: \[\{port: ([0-9]+),.*/\1/p' <<<"$reach")" = "$(sed -nE 's/.*\{name: https, containerPort: ([0-9]+)\}.*/\1/p' <<<"$simulator")" ] ||
	note "ABOM's egress proxy reaches the simulator on another port than it serves GitHub's surface on"
port=$(doc Service abom-sim "$simout" | sed -nE 's/.*\{name: https, port: ([0-9]+), targetPort: https\}.*/\1/p')
[ "$(grep -oE -- '--private=[^ "]+' "$out" | sort -u)" = "--private=abom-sim.abom-sim.svc:$port" ] ||
	note "ABOM's listeners reach the simulated GitHub elsewhere than at the simulator's Service"
# Prometheus's pods, as the Prometheus Operator labels those of the Prometheus ABOM's chart renders, and a worker's,
# as the coordinator labels a Job's.
cr=$(awk '/^kind: Prometheus$/ {on = 1} on && /^  name: / {print $2; exit}' "$out")
prometheus=$(printf '%s\n' app.kubernetes.io/name=prometheus "app.kubernetes.io/instance=$cr" "operator.prometheus.io/name=$cr" "prometheus=$cr" | sort)
worker=$(printf '%s\n' app.kubernetes.io/name=codeql-abom app.kubernetes.io/instance=abom app.kubernetes.io/component=worker | sort)
admitted=$(doc NetworkPolicy abom-sim "$simout" | awk '/^    - from:/ {n = 0} /^        - \{/ {peer[++n] = $0}
	/^      ports: / {for (i = 1; i <= n; i++) print $0 "\t" peer[i]; n = 0}')
# admits port labels — whether the simulator admits to the port a peer in ABOM's namespace that selects a pod so
# labelled, and no worker.
admits() {
	local ports peer selected
	while IFS=$'\t' read -r ports peer; do
		[[ $ports == *"{port: $1,"* && $peer == *'{kubernetes.io/metadata.name: abom}'* ]] || continue
		selected=$(sed -nE 's/.*podSelector: \{matchLabels: (\{[^}]*\})\}.*/\1/p' <<<"$peer" | pairs)
		within "$selected" "$2" && ! within "$selected" "$worker" && return 0
	done <<<"$admitted"
	return 1
}
admits 8443 "$(doc Deployment abom-coordinator | labels 6)" || note "the simulator does not admit ABOM's coordinator to GitHub's surface"
admits 8443 "$(doc Deployment abom-egress-proxy | labels 6)" || note "the simulator does not admit ABOM's egress proxy to GitHub's surface"
admits 9443 "$(doc Deployment abom-coordinator | labels 6)" || note "the simulator does not admit ABOM's coordinator to its controls"
admits 9443 "$prometheus" || note "the simulator does not admit ABOM's Prometheus to its controls"
[ "$(grep -c . <<<"$admitted")" = 4 ] && [ "$(grep -cF '{port: 8443,' <<<"$admitted")" = 2 ] ||
	note "the simulator admits more of ABOM than its coordinator, egress proxy and Prometheus"
selects=$(doc Prometheus "$cr" | awk '$0 == "  serviceMonitorSelector:" {on = 1; next} on && !/^    / {on = 0} on && /^      /' |
	sed -E 's/^ +//; s/"//g; s/: /=/' | sort)
if [ "$selects" != release=abom ] || ! within "$selects" "$(doc ServiceMonitor abom-sim "$simout" | labels 2)"; then
	note "the simulator's ServiceMonitor is not labelled with the release ABOM's Prometheus selects monitors by"
fi
doc Prometheus "$cr" | has -xF '  serviceMonitorNamespaceSelector: {}' ||
	note "ABOM's Prometheus does not select monitors in the simulator's namespace"

if [ $fail -eq 0 ]; then
	echo "check-chart: the charts lint, render $profiles profiles and refuse $refusals"
fi
exit $fail
