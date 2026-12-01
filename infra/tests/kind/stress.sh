#!/usr/bin/env bash
# Crawls a simulated enterprise on the kind cluster up.sh sizes to the whole Docker VM, and records what
# the coordinator, its store, the egress proxy, the simulator and every analysis Job do while the
# workers are saturated. Nothing it reads is a real repository: abom-sim serves a synthetic world in
# GitHub's place, and the oracle checks the crawl against it edge for edge. Meant for a machine with
# cores to spare, not a laptop.
#
#   ABOM_STRESS_REPOS           repositories in the world (default 2000)
#   ABOM_STRESS_SEED            the world's seed (default 1)
#   ABOM_STRESS_PROFILE         a profile JSON the world is drawn from (default: the built-in one)
#   ABOM_STRESS_LATENCY         how long the simulated GitHub takes to answer each request (default 100ms)
#   ABOM_STRESS_LIMITS          the simulated GitHub's rate limits: enterprise, an enterprise installation's, or off to
#                               measure the cluster rather than GitHub's budget (default enterprise)
#   ABOM_STRESS_DELIVERY_LOSS   share of webhook deliveries the simulated GitHub never sends, from 0 to 1, as GitHub
#                               sometimes does; the same ones each run of a world (default 0)
#   ABOM_STRESS_DELIVERY_DELAY  longest a delivery waits to be sent, such as 30s (default 0s)
#   ABOM_STRESS_ARGS            serve flags the coordinator is given besides the chart's, separated by spaces
#   ABOM_STRESS_RAMP            simulated seconds a second the world's clock runs at in each step, such as
#                               "30 60 120 240"; each commit is pushed to the coordinator as it lands, and the
#                               summary names the first step analysis did not keep up with (default 0: held)
#   ABOM_STRESS_STEP_MINUTES    minutes each step runs (default 30)
#   ABOM_STRESS_SETTLE_MINUTES  most minutes to wait, clock held, for the first crawl to drain before any load (default 0)
#   ABOM_STRESS_INTERVAL        seconds between samples (default 15)
#   ABOM_STRESS_OUT             where samples and the summary go (default .abom/tmp/stress-<time>)
#   ABOM_STRESS_PORT            loopback port for the coordinator (default: one kubectl chooses)
#   ABOM_STRESS_REQUEST_LIMIT   seconds a sampled request may take before it counts as unanswered (default 30)
#   ABOM_STRESS_FRESH           1 empties the store and starts the world's clock at its anchor, as for a new world, so a
#                               run repeats an earlier one from the same start (default 0: go on from where the last stood)
# and up.sh's own, which size the cluster and the chart.
set -euo pipefail
cd "$(dirname "$0")/../../.."
# shellcheck source=infra/tests/kind/lib.sh
. infra/tests/kind/lib.sh

need kind kubectl helm docker go curl jq openssl

repos=${ABOM_STRESS_REPOS:-2000}
seed=${ABOM_STRESS_SEED:-1}
profile=${ABOM_STRESS_PROFILE:-}
# An instant GitHub flatters every probe, listing and clone a crawl makes.
latency=${ABOM_STRESS_LATENCY:-100ms}
limits=${ABOM_STRESS_LIMITS:-enterprise}
delivery_loss=${ABOM_STRESS_DELIVERY_LOSS:-0}
delivery_delay=${ABOM_STRESS_DELIVERY_DELAY:-0s}
read -ra ramp <<<"${ABOM_STRESS_RAMP:-0}"
step_minutes=${ABOM_STRESS_STEP_MINUTES:-30}
settle_minutes=${ABOM_STRESS_SETTLE_MINUTES:-0}
interval=${ABOM_STRESS_INTERVAL:-15}
limit=${ABOM_STRESS_REQUEST_LIMIT:-30}
fresh=${ABOM_STRESS_FRESH:-0}
out=${ABOM_STRESS_OUT:-.abom/tmp/stress-$(date +%Y%m%d-%H%M%S)}
valid ABOM_STRESS_REPOS "$repos" '^[1-9][0-9]*$' "a number of repositories"
valid ABOM_STRESS_SEED "$seed" '^[0-9]+$' "a seed"
valid ABOM_STRESS_LATENCY "$latency" '^[0-9]+(ms|s|m)$' "a duration such as 100ms"
valid ABOM_STRESS_LIMITS "$limits" '^(enterprise|off)$' "enterprise or off"
valid ABOM_STRESS_DELIVERY_LOSS "$delivery_loss" '^(0(\.[0-9]+)?|1)$' "a share from 0 to 1"
valid ABOM_STRESS_DELIVERY_DELAY "$delivery_delay" '^[0-9]+(ms|s|m)$' "a duration such as 30s"
for rate in "${ramp[@]}"; do valid ABOM_STRESS_RAMP "$rate" '^[0-9]+(\.[0-9]+)?$' "simulated seconds a second"; done
for n in "$step_minutes" "$settle_minutes" "$interval" "$limit"; do valid "a number of minutes or seconds" "$n" '^[0-9]+$' "a number"; done
[ -z "$profile" ] || [ -f "$profile" ] || die "ABOM_STRESS_PROFILE names $profile, which is not a file"
valid ABOM_STRESS_OUT "$out" '^[^[:space:]]+$' "a directory named without spaces"
[ -z "${ABOM_STRESS_PORT:-}" ] || valid ABOM_STRESS_PORT "$ABOM_STRESS_PORT" '^[1-9][0-9]*$' "a port"

sim=.abom/kind-sim
mkdir -p "$out" "$sim" .abom/bin
world_flags=(--seed "$seed" --repos "$repos" --pool testdata/corpus)
[ -z "$profile" ] || world_flags+=(--profile "$profile")
# The coordinator reads the simulator's relay channel as it would read smee.io's, on the simulator's
# controls; like a smee.io channel's, its name is drawn once and kept, and only you may read it.
[ -s "$sim/channel" ] || (umask 077 && openssl rand -hex 16 >"$sim/channel")
chmod 600 "$sim/channel"
channel=$(cat "$sim/channel")
valid "$sim/channel" "$channel" '^[0-9a-f]{32}$' "a channel name"
# A kept store already took the commits up to where the last run's clock stood, so the clock goes on
# from there: started at the anchor again, it would push those again, as repeats ABOM drops, and
# rewind every repository it changed. The simulator starts at its anchor for any other world.
[ "$fresh" != 1 ] || rm -f "$sim/clock"

"$here/up.sh" cluster
# An earlier stress.sh installed the monitoring in a namespace of its own, under names the chart's stack takes.
# Uninstalling its releases removes their ClusterRoles, ClusterRoleBindings and webhook configurations, which
# deleting the namespace alone would leave; the PriorityClass it applied by hand, which Helm would refuse to
# adopt, goes by name.
if k get namespace monitoring >/dev/null 2>&1 ||
  [ -n "$(k get priorityclass --field-selector metadata.name=abom-monitoring -l '!app.kubernetes.io/managed-by' -o name)" ]; then
  die "the $cluster cluster holds the monitoring an earlier stress.sh installed, whose names the chart's stack takes; remove it with:
  helm --kube-context $context -n monitoring uninstall monitoring tempo --ignore-not-found
  helm --kube-context $context -n abom-deps uninstall postgres-exporter --ignore-not-found
  kubectl --context $context delete namespace monitoring --ignore-not-found
  kubectl --context $context delete priorityclass abom-monitoring --ignore-not-found"
fi
# An earlier stress.sh applied the simulator with kubectl, under the names its chart takes, which Helm refuses to
# adopt. Its namespace holds nothing the harness does not make again on each run.
if [ -n "$(k get priorityclass --field-selector metadata.name=abom-sim -l '!app.kubernetes.io/managed-by' -o name)" ] ||
  [ -n "$(k -n abom-sim get deployment --field-selector metadata.name=abom-sim -l '!app.kubernetes.io/managed-by' -o name)" ]; then
  die "the $cluster cluster holds the simulator an earlier stress.sh applied, whose names its chart takes; remove it with:
  kubectl --context $context delete namespace abom-sim --ignore-not-found
  kubectl --context $context delete priorityclass abom-sim --ignore-not-found"
fi

# The simulator's App key, webhook secret and certificate are made once and kept, so the coordinator's
# App and the simulator's agree across reruns. The certificate names the loopback address too, which
# the harness reaches the controls at through a port-forward.
go build -o .abom/bin/abom-sim ./cmd/abom-sim
api=https://abom-sim.abom-sim.svc/api/v3
[ -f "$sim/github-app/app.json" ] || .abom/bin/abom-sim app --data "$sim" --out "$sim/github-app" --api-url "$api"
if ! openssl x509 -in "$sim/tls/tls.crt" -noout -text 2>/dev/null | grep -q 'IP Address:127.0.0.1'; then
  rm -rf "$sim/tls"
  .abom/bin/abom-sim tls --out "$sim/tls" --hosts abom-sim.abom-sim.svc,abom-sim.abom-sim.svc.cluster.local,abom-sim,127.0.0.1
fi
start_at=$(.abom/bin/abom-sim clock --resume "$sim/clock")

# ABOM's chart runs Prometheus, Grafana and Tempo beside ABOM, as monitoring/values.yaml turns on, and carries the
# Prometheus Operator's CRDs. Helm installs CRDs only with a release's first install and never upgrades them, so
# they are applied first, as before any upgrade of the chart: the simulator's ServiceMonitor, and ABOM's monitors
# and alerts, then render in their releases' first installs, once the API server serves them.
helm show crds infra/k8s/helm/codeql-abom | k apply --server-side --force-conflicts -o name -f - |
  xargs kubectl --context "$context" wait --for=condition=Established --timeout=120s >/dev/null

# The simulator is a release of its own, in a namespace of its own. Its chart reads the Secrets and the authority
# made here, and makes none of them.
built abom-sim simulator
sim_tag=$tag
k create namespace abom-sim --dry-run=client -o yaml | apply
k -n abom-sim create secret generic abom-sim-app --dry-run=client -o yaml \
  --from-file="$sim/app-key.pem" --from-file="$sim/webhook-secret" | apply
k -n abom-sim create secret tls abom-sim-tls --cert="$sim/tls/tls.crt" --key="$sim/tls/tls.key" --dry-run=client -o yaml | apply
k -n abom-sim create configmap abom-sim-ca --from-file=ca.crt="$sim/tls/ca.crt" --dry-run=client -o yaml | apply
# The seed is given as a string, which no float rounds, and a profile as the text of its file.
sim_profile=(--arg profile "")
[ -z "$profile" ] || sim_profile=(--rawfile profile "$profile")
jq -n --arg tag "$sim_tag" --arg seed "$seed" --argjson repos "$repos" --arg start "$start_at" "${sim_profile[@]}" \
  --arg channel "$channel" --arg latency "$latency" --arg limits "$limits" --argjson lost "$delivery_loss" \
  --arg delay "$delivery_delay" --arg tls "$(openssl dgst -sha256 "$sim/tls/tls.crt" | awk '{print $NF}')" \
  '{image: {tag: $tag}, world: {seed: $seed, repos: $repos, profile: $profile, startAt: $start},
    relay: {channel: $channel}, latency: $latency, limits: $limits, deliveries: {lost: $lost, delayedUpTo: $delay},
    tlsDigest: $tls, placement: {nodeSelector: {"abom.github.com/nodes": "system"}}}' >"$out/abom-sim.json"
h upgrade --install abom-sim infra/k8s/helm/abom-sim -n abom-sim -f "$out/abom-sim.json" >/dev/null
k -n abom-sim rollout status deploy/abom-sim --timeout=300s

# forward keeps a port-forward open for as long as the run lasts: one ends with the pod it reached, and
# a coordinator that loses its lease is replaced, so it is started again, on the port first chosen.
# Stopping it stops the port-forward it is running, which killing a backgrounded subshell alone leaves.
forwards=()
forwarded() { awk 'sub(/^Forwarding from 127\.0\.0\.1:/, "") {sub(/ .*/, ""); print; exit}' "$1"; }
forward() {
  local target=$3 remote=$4 log=$out/$1-forward.log chosen=${5:-}
  # shellcheck disable=SC2094 # the loop learns the port kubectl chose from what it wrote
  {
    local child=
    trap '[ -z "$child" ] || kill "$child" 2>/dev/null; exit 0' TERM INT
    while :; do
      kubectl --context "$context" -n "$2" port-forward "$target" "$chosen:$remote" &
      child=$!
      for _ in $(seq 1 30); do
        [ -n "$chosen" ] || chosen=$(forwarded "$log")
        [ -n "$chosen" ] && break
        sleep 1
      done
      wait "$child" || true
      sleep 1
    done
  } >"$log" 2>&1 &
  forwards+=("$!")
  for _ in $(seq 1 30); do
    port=$(forwarded "$log")
    [ -n "$port" ] && return
    sleep 1
  done
  cat "$log" >&2
  die "no port-forward to $target"
}

# The simulator's controls: its clock, its identity and the freshness readings.
forward simulator abom-sim svc/abom-sim 9443
sim_flags=(--sim "https://127.0.0.1:$port" --ca "$sim/tls/ca.crt")
identity=$(curl -fsS -m 60 --cacert "$sim/tls/ca.crt" "https://127.0.0.1:$port/_sim/identity")
world=$(jq -r .world <<<"$identity")
valid "the simulator's world" "$world" '^w-[0-9a-f]{12}$' "a world"
# Every organization of the world is declared owned, each read through its own installation.
read -ra orgs <<<"$(jq -r '.orgs | join(" ")' <<<"$identity")"
for org in "${orgs[@]}"; do valid "the simulator's organization" "$org" '^sim--[a-z0-9-]+$' "an organization"; done
echo "stress.sh: the simulator serves world $world, ${#orgs[@]} organizations"

# A store marked with another world refuses to open, so a new world starts from an empty one.
k create namespace abom --dry-run=client -o yaml | apply
k -n abom create configmap abom-sim-ca --from-file=ca.crt="$sim/tls/ca.crt" --dry-run=client -o yaml | apply
if { [ "$fresh" = 1 ] || [ "$(cat "$sim/world" 2>/dev/null)" != "$world" ]; } && k -n abom-deps get deploy/postgres >/dev/null 2>&1; then
  k -n abom scale deploy/abom-coordinator --replicas=0 >/dev/null 2>&1 || true
  k -n abom-deps exec deploy/postgres -- psql -U abom -d abom -c 'DROP SCHEMA public CASCADE; CREATE SCHEMA public;' >/dev/null
  k -n abom delete jobs -l app.kubernetes.io/component=worker --ignore-not-found >/dev/null
  echo "stress.sh: emptied the store of the world it held"
fi
echo "$world" >"$sim/world"

# Grafana's admin password and the store exporter's are made on the first run and kept only in the cluster, as
# up.sh keeps its own; the exporter reads the store as a role of its own, never as ABOM.
kept() { k -n abom get secret "$1" -o "jsonpath={.data.$2}" 2>/dev/null | openssl base64 -d -A || true; }
grafana_password=$(kept abom-grafana-admin admin-password)
[ -n "$grafana_password" ] || grafana_password=$(openssl rand -hex 24)
exporter_password=$(kept abom-postgres-exporter DATA_SOURCE_NAME | sed -n 's#^postgresql://exporter:\([0-9a-f]*\)@.*#\1#p')
[ -n "$exporter_password" ] || exporter_password=$(openssl rand -hex 24)
k -n abom create secret generic abom-grafana-admin --dry-run=client -o yaml \
  --from-env-file=<(printf 'admin-user=admin\nadmin-password=%s\n' "$grafana_password") | apply
# Put together from parts, as up.sh puts the store's URL together.
login="exporter:$exporter_password"
k -n abom create secret generic abom-postgres-exporter --dry-run=client -o yaml \
  --from-env-file=<(printf 'DATA_SOURCE_NAME=postgresql://%s@postgres.abom-deps.svc:5432/abom?sslmode=disable\n' "$login") | apply

# The simulator builds no code scanning database and runs no code scanning, so a push held for code
# scanning's analysis would wait out the hold for nothing, and every hold would read as change lag.
read -ra stress_args <<<"${ABOM_STRESS_ARGS:-}"
jq -n --arg world "$world" '{simulation: {world: $world}, coordinator: {extraArgs: $ARGS.positional}}' \
  --args -- "--events-relay=https://abom-sim.abom-sim.svc:9443/relay/$channel" --code-scanning-wait=0 \
  ${stress_args[@]+"${stress_args[@]}"} >"$out/values.json"
ABOM_APP_DIR="$sim/github-app" ABOM_KIND_VALUES="$here/simulator/values.yaml $here/monitoring/values.yaml $out/values.json" \
  "$here/up.sh"

# The exporter's role reads the statistics views pg_monitor grants and none of ABOM's tables. Its password
# leaves pg_stat_statements with the reset below.
k -n abom-deps exec -i deploy/postgres -- psql -U abom -d abom -q -v ON_ERROR_STOP=1 >/dev/null <<SQL
SET client_min_messages = warning;
DO \$\$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'exporter') THEN CREATE ROLE exporter; END IF;
END \$\$;
ALTER ROLE exporter WITH LOGIN PASSWORD '$exporter_password';
GRANT pg_monitor TO exporter;
SQL
# What measures the run answers before it starts.
for workload in deploy/monitoring-operator deploy/monitoring-kube-state-metrics deploy/monitoring-grafana \
  statefulset/monitoring-tempo deploy/monitoring-postgres-exporter; do
  k -n abom rollout status "$workload" --timeout=15m
done
k -n abom wait --for=condition=Available prometheus/monitoring-prometheus --timeout=15m >/dev/null
k -n abom rollout restart deploy/abom-coordinator >/dev/null
k -n abom rollout status deploy/abom-coordinator --timeout=300s
declare_flags=()
for org in "${orgs[@]}"; do declare_flags+=(--org "$org"); done
k -n abom exec deploy/abom-coordinator -c coordinator -- codeql-abom own "${declare_flags[@]}"
k -n abom-deps exec deploy/postgres -- psql -U abom -d abom -c 'SELECT pg_stat_statements_reset();' >/dev/null

# What a worker reaches must not move the world's clock, and that rests on NetworkPolicy: a pod labelled
# as a worker tries the controls, and a run whose policies are not enforced stops here.
probed=$(k -n abom run abom-probe-controls --rm -i --restart=Never --quiet --image="abom-sim:$sim_tag" \
  --labels=app.kubernetes.io/name=codeql-abom,app.kubernetes.io/instance=abom,app.kubernetes.io/component=worker,abom.github.com/pool=discovery \
  --override-type=strategic --overrides="$(cat "$here/simulator/probe.json")" --command -- bash -c \
  'getent hosts abom-sim.abom-sim.svc >/dev/null || { echo unresolved; exit; }
   if timeout 5 bash -c "</dev/tcp/abom-sim.abom-sim.svc/9443"; then echo reached; else echo blocked; fi' 2>&1 || true)
[ "$(tail -n 1 <<<"$probed")" = blocked ] ||
  die "a worker-labelled pod was not shown unable to reach the simulator's controls on :9443 ($probed); is NetworkPolicy enforced?"

forward coordinator abom svc/abom 8080 "${ABOM_STRESS_PORT:-}"
base=http://127.0.0.1:$port
# Whatever answers on the port must be this cluster's coordinator: a run that measures another ABOM
# on the same machine records a crawl nothing in the cluster made.
workdir=$(curl -fsS -m 60 "$base/api/discovery/status" | jq -r .status.workDir)
[ "$workdir" = /var/lib/abom/work ] || die "$base is not the cluster's coordinator (work dir $workdir)"
control() { curl -fsS -m 60 -X POST -H 'X-Abom-Control: 1' "$base/api/discovery/$1" >/dev/null; }

forward prometheus abom svc/prometheus-operated 9090
prom=http://127.0.0.1:$port
clock() { .abom/bin/abom-sim clock "${sim_flags[@]}" "$@"; }
# Each repository's analyzed commit, as the store records it: the commit its graph came from, which
# stays put until a new analysis replaces it.
analyzed() {
  k -n abom-deps exec deploy/postgres -- psql -U abom -d abom -At -F $'\t' -c \
    "SELECT owner || '/' || repo, COALESCE(resolved_sha, '') FROM abom_frontier
     WHERE ref = '' AND lower(node_key) = lower(owner || '/' || repo)"
}
# What the run measured: the world stops changing, so what is left to analyze is finite; then the
# crawl stops and what runs finishes, so the store's reading, the graph and the oracle all meet one
# state. Written once, by finish, however the run ends.
report() {
  clock --accel 0 --save "$sim/clock" ||
    echo "stress.sh: where the world's clock stood was not kept; the next run should set ABOM_STRESS_FRESH=1" >&2
  control pause
  for _ in $(seq 1 90); do
    running_now=$(curl -fsS -m "$limit" "$base/api/discovery/status" 2>/dev/null | jq -r '.frontier.running // ""' 2>/dev/null)
    [ "$running_now" = 0 ] && break
    sleep 10
  done
  [ "$running_now" = 0 ] || echo "stress.sh: analyses were still running fifteen minutes after the pause; the oracle may meet one half-written" >&2
  analyzed >"$out/analyzed.tsv"
  .abom/bin/abom-sim lag "${sim_flags[@]}" --analyzed "$out/analyzed.tsv" --out "$out/freshness.csv" | tee -a "$out/freshness.txt"
  k -n abom get events --sort-by=.lastTimestamp >"$out/events.txt"
  k get events -A --field-selector reason=Preempted >"$out/preemptions.txt" 2>&1 || true
  k get events -A --field-selector reason=Evicted >"$out/evictions.txt" 2>&1 || true
  k -n abom get pods -o wide >"$out/pods.txt"
  k -n abom-deps exec deploy/postgres -- psql -U abom -d abom -At -F $'\t' -c \
    "SELECT calls, round(total_exec_time::numeric, 1), round(mean_exec_time::numeric, 2), rows, left(regexp_replace(query, '\s+', ' ', 'g'), 160)
     FROM pg_stat_statements ORDER BY total_exec_time DESC LIMIT 40" >"$out/pg-statements.tsv" || true

  # The crawl against the world, edge for edge, each repository at the commit ABOM analyzed.
  .abom/bin/abom-sim oracle "${world_flags[@]}" "${sim_flags[@]}" --abom "$base" --analyzed "$out/analyzed.tsv" \
    --out "$out/oracle.json" --show 20 | tee "$out/oracle.txt" || true

  # Every series of the run, kept beside the samples: open it with promtool or a Prometheus pointed at it.
  snapshot=$(curl -fsS -m 600 -X POST "$prom/api/v1/admin/tsdb/snapshot" | jq -r '.data.name // ""' || true)
  holder=$(k -n abom get pods -l app.kubernetes.io/name=prometheus,operator.prometheus.io/name=monitoring-prometheus \
    -o jsonpath='{.items[0].metadata.name}')
  # The Prometheus image has no tar or shell to copy with, so the snapshot is read from the kind
  # node holding its volume, an emptyDir under the kubelet's directory.
  node=$(k -n abom get pod "$holder" -o jsonpath='{.spec.nodeName}')
  volume=$(k -n abom get pod "$holder" \
    -o jsonpath='{.spec.containers[?(@.name=="prometheus")].volumeMounts[?(@.mountPath=="/prometheus")].name}')
  held=/var/lib/kubelet/pods/$(k -n abom get pod "$holder" -o jsonpath='{.metadata.uid}')/volumes/kubernetes.io~empty-dir/$volume/snapshots
  # Each name is used in a path on the node, and one is removed there, so each must be only a name.
  if [[ "$snapshot" =~ ^[0-9]{8}T[0-9]{6}Z-[0-9a-f]+$ && "$node" =~ ^[a-z0-9.-]+$ && "$held" =~ ^[a-zA-Z0-9/_.~-]+$ ]] &&
    mkdir -p "$out/tsdb" && docker exec "$node" tar -C "$held/$snapshot" -cf - . | tar -C "$out/tsdb" -xf -; then
    docker exec "$node" rm -rf "${held:?}/${snapshot:?}" || true
  else
    echo "stress.sh: no TSDB snapshot was kept" >&2
  fi

  image=$(k -n abom get deploy/abom-coordinator -o jsonpath='{.spec.template.spec.containers[0].image}')
  .abom/bin/abom-sim report summary --samples "$out/samples.csv" --world "$world" --seed "$seed" --repos "$repos" \
    --profile "${profile:-default}" --image "$image" --latency "$latency" --limits "$limits" \
    --deliveries-lost "$delivery_loss" --deliveries-delayed-up-to "$delivery_delay" | tee "$out/summary.txt"
  .abom/bin/abom-sim report steps --prom "$prom" --steps "$out/steps.csv" --samples "$out/samples.csv" \
    --out "$out/steps.json" | tee -a "$out/summary.txt"
  echo "Samples, top, freshness, statements, events, the oracle's report and the steps are in $out."
  echo "Dashboards: kubectl --context $context -n abom port-forward svc/monitoring-grafana 3000:80, then open"
  echo "http://127.0.0.1:3000/dashboards?tag=abom"
}
# However the run ends, the crawl it started stops with it, the world stops changing, and what it ran
# is reported: an interrupted run's samples, snapshot and verdict are what it was run for. A second
# interrupt skips the report.
finish() {
  trap - INT TERM
  if [ -n "${started:-}" ]; then
    set +e
    report
  fi
  clock --accel 0 2>/dev/null || true
  control pause 2>/dev/null || echo "stress.sh: discovery may still be running; pause it in the interface" >&2
  kill ${forwards[@]+"${forwards[@]}"} 2>/dev/null || true
}
trap finish EXIT
trap 'echo "stress.sh: interrupted; reporting what ran (interrupt again to skip it)" >&2; exit 130' INT TERM
clock --accel 0
control start
# A coordinator restarted mid-run, as one that loses its lease is, goes on crawling rather than
# leaving the rest of the run to measure a paused crawl.
curl -fsS -m 60 -X POST -H 'X-Abom-Control: 1' -H 'Content-Type: application/json' -d '{"resume": true}' \
  "$base/api/discovery/resume-on-start" >/dev/null
started=$(date +%s)

# What the machine actually spends, beside what Kubernetes reports: each node is a container on the
# Docker VM, and the host runs the VM. Utilization is measured, never inferred from Jobs running.
analysis=$(k get nodes -l abom.github.com/nodes=analysis -o jsonpath='{range .items[*]}{.metadata.name}{" "}{end}')
offered=$(k get nodes -l abom.github.com/nodes=analysis -o jsonpath='{range .items[*]}{.status.allocatable.cpu}{" "}{end}' |
  awk '{for (i = 1; i <= NF; i++) s += ($i ~ /m$/) ? substr($i, 1, length($i) - 1) / 1000 : $i} END {printf "%.1f", s}')
host_busy() {
  if [ "$(uname)" = Darwin ]; then
    top -l 2 -n 0 -s 1 | awk '/^CPU usage/ {idle=$7} END {sub("%", "", idle); printf "%.1f", 100 - idle}'
  else
    vmstat 1 2 | awk 'END {printf "%.1f", 100 - $15}'
  fi
}
read -ra nodes <<<"$(docker ps --filter label=io.x-k8s.kind.cluster="$cluster" --format '{{.Names}}' | tr '\n' ' ')"
node_cpu() {
  docker stats --no-stream --format '{{.Name}} {{.CPUPerc}} {{.MemUsage}}' "${nodes[@]}" | tee -a "$out/nodes.txt" |
    awk -v want=" $analysis " 'index(want, " " $1 " ") {sub("%", "", $2); s += $2 / 100} END {printf "%.2f", s}'
}

# Each sample: how long the coordinator takes to answer while Jobs run, how many Jobs run against how
# many it may run, what every pod uses, and what the simulator and the coordinator count.
echo "time,elapsed,summary_seconds,status_seconds,graph_seconds,jobs_running,concurrency,pods_pending,analyzed,done,queued,running,coordinator_restarts,analysis_cores,analysis_offered,host_busy,simulator_restarts" >"$out/samples.csv"
# A sample that cannot be read, such as metrics not yet collected for a new pod, is a gap in the
# record, not a reason to stop recording.
set +e
# curl writes the time it took even when it fails, so a failure is said alone.
timed() { local took; took=$(curl -o /dev/null -fsS -m "$limit" -w '%{time_total}' "$1" 2>/dev/null) && echo "$took" || echo fail; }
sample() {
  now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  summary=$(timed "$base/api/summary")
  graph=$(timed "$base/api/graph/version")
  if status=$(curl -fsS -m "$limit" -w '\n%{time_total}' "$base/api/discovery/status" 2>/dev/null); then
    body=$(sed '$d' <<<"$status") took=$(tail -n 1 <<<"$status")
  else
    body='{}' took=fail
  fi
  printf '{"time":"%s","status":%s}\n' "$now" "$body" >>"$out/discovery.jsonl"
  counts=$(jq -r '[.status.analyzed, .frontier.done, .frontier.queued, .frontier.running]
    | map(if . == null then "" else tostring end) | join(",")' <<<"$body" 2>/dev/null || echo ",,,")
  concurrency=$(jq -r '.status.concurrency // ""' <<<"$body" 2>/dev/null)
  IFS=, read -r _ _ queued_now running_now <<<"$counts"
  running=$(k -n abom get jobs -l app.kubernetes.io/component=worker -o json | jq '[.items[] | select((.status.active // 0) > 0)] | length')
  pending=$(k -n abom get pods -l app.kubernetes.io/component=worker --field-selector=status.phase=Pending --no-headers 2>/dev/null | wc -l | tr -d ' ')
  restarts=$(k -n abom get pods -l app.kubernetes.io/component=coordinator \
    -o jsonpath='{range .items[*]}{.status.containerStatuses[0].restartCount}{end}')
  sim_restarts=$(k -n abom-sim get pods -l app.kubernetes.io/name=abom-sim \
    -o jsonpath='{range .items[*]}{.status.containerStatuses[0].restartCount}{end}')
  echo "== $now" >>"$out/nodes.txt"
  cores=$(node_cpu) busy=$(host_busy)
  echo "$now,$(($(date +%s) - started)),$summary,$took,$graph,$running,$concurrency,$pending,$counts,${restarts:-0},$cores,$offered,$busy,${sim_restarts:-0}" >>"$out/samples.csv"
  [ "${running:-0}" -gt 0 ] && ran=1
  # Listing a large organization before the first Job takes minutes, and is progress: only a crawl
  # that queues nothing new for five minutes while no Job has run is one nothing will load.
  if [ "$counts" != "${last_counts:-}" ]; then
    last_counts=$counts moved=$(date +%s)
  fi
  if [ -z "${ran:-}" ] && [ $(($(date +%s) - ${moved:-$started})) -gt 300 ]; then
    echo "stress.sh: no analysis Job ran, and discovery queued nothing new, in five minutes, so nothing here is under load; stopping" >&2
    exit 1
  fi
  {
    echo "== $now"
    k top nodes --no-headers 2>/dev/null
    for ns in abom abom-deps abom-sim; do k top pods -n "$ns" --containers --no-headers 2>/dev/null; done
  } >>"$out/top.txt"
  # Where ABOM's analysis stands against the commits made during the run.
  analyzed | .abom/bin/abom-sim lag "${sim_flags[@]}" --analyzed - --out "$out/freshness.csv" >>"$out/freshness.txt" 2>&1
}

# The load is how fast the world's clock runs. The first crawl drains first if asked, clock held, so
# that what the steps measure is changes and not it; each step then sets the clock and samples.
echo "step,accel,start,end" >"$out/steps.csv"
if [ "$settle_minutes" -gt 0 ]; then
  from=$(date +%s) idle=0
  while [ "$(date +%s)" -lt $((from + settle_minutes * 60)) ]; do
    sample
    # Nothing is queued before the first cycle lists the organization, nor between cycles, so the
    # crawl has drained only once Jobs have run and the queue has stayed empty for three samples.
    if [ -n "${ran:-}" ] && [ "$queued_now" = 0 ] && [ "$running_now" = 0 ]; then idle=$((idle + 1)); else idle=0; fi
    [ "$idle" -ge 3 ] && break
    sleep "$interval"
  done
  echo "settle,0,$from,$(date +%s)" >>"$out/steps.csv"
fi
for i in "${!ramp[@]}"; do
  clock --accel "${ramp[$i]}" || echo "stress.sh: the simulator refused clock rate ${ramp[$i]}" >&2
  from=$(date +%s)
  while [ "$(date +%s)" -lt $((from + step_minutes * 60)) ]; do
    sample
    sleep "$interval"
  done
  echo "$((i + 1)),${ramp[$i]},$from,$(date +%s)" >>"$out/steps.csv"
done

# The report is finish's to write, as the run ends, so a run that is interrupted reports what it ran too.
