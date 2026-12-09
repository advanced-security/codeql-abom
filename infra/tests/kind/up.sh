#!/usr/bin/env bash
# Brings up ABOM on a local kind cluster, or brings an existing one up to date: the cluster, sized to
# the Docker VM; the workload PKI (cert-manager, trust-manager, csi-driver-spiffe); PostgreSQL and an
# S3-compatible store beside it; then the chart. Safe to run again.
#
#   up.sh            all of it
#   up.sh cluster    the cluster alone, which stress.sh puts the simulator on first
#
# The cluster is a control plane, a system node for ABOM's control pods and what they depend on, and
# nodes set aside for analysis. Every kind node reports the whole VM, so each reserves the rest of it:
# what the nodes offer sums to what is there, and a pod over its node's share is throttled or evicted
# as it would be on a machine of its own. These size it, when it is created:
#   ABOM_KIND_ANALYSIS_NODES    nodes set aside for analysis (default 2)
#   ABOM_KIND_SYSTEM_CPU        CPUs the system node offers (default 8)
#   ABOM_KIND_SYSTEM_MEMORY     GiB it offers (default 56)
#   ABOM_KIND_MAX_PODS          pods each analysis node may run; the kubelet's own 110 caps two nodes near
#                               200 Jobs (default 250)
#   ABOM_KIND_EVENT_TTL         how long the API server keeps an event: each Job leaves about 14, so etcd
#                               holds what an hour of attempts left unless this is shorter (default 30m)
# The chart's defaults are for a real cluster; values.yaml here sizes it for kind, and these override it:
#   ABOM_KIND_CONCURRENCY       analysis Jobs at once
#   ABOM_KIND_WORKER_CPU        CPU each discovery Job requests
#   ABOM_KIND_WORKER_CPU_LIMIT  CPU it may use; 0 lets it use whatever its node has idle
#   ABOM_KIND_WORKER_MEMORY     memory each discovery Job may use
#   ABOM_APP_DIR                GitHub App directory to read as (default .abom/db/github-app; absent reads
#                               public only)
#   ABOM_HOME_APP_DIR           the home App's directory, which signs people in, opens exports and mints
#                               sessions' Copilot tokens (default .abom/db/github-app-home; absent offers none)
#   ABOM_KIND_VALUES            values files layered over these, separated by spaces, such as stress.sh's
set -euo pipefail
cd "$(dirname "$0")/../../.."
# shellcheck source=infra/tests/kind/lib.sh
. infra/tests/kind/lib.sh

need kind kubectl helm docker openssl
app_dir=${ABOM_APP_DIR:-.abom/db/github-app}
home_dir=${ABOM_HOME_APP_DIR:-.abom/db/github-app-home}

# cluster creates the cluster sized to the VM, or checks the one that exists sets analysis apart.
cluster() {
  if kind get clusters 2>/dev/null | grep -qx "$cluster"; then
    [ "$(k get nodes --no-headers -l abom.github.com/nodes=analysis | wc -l)" -ge 1 ] ||
      die "the $cluster cluster sets no node aside for analysis; delete it with: kind delete cluster --name $cluster"
    return
  fi
  local analysis_nodes=${ABOM_KIND_ANALYSIS_NODES:-2} system_cpu=${ABOM_KIND_SYSTEM_CPU:-8}
  local system_memory=${ABOM_KIND_SYSTEM_MEMORY:-56} max_pods=${ABOM_KIND_MAX_PODS:-250}
  local event_ttl=${ABOM_KIND_EVENT_TTL:-30m} plane_cpu=2 plane_memory=8 cpus bytes gib config=.abom/kind/cluster.yaml
  valid ABOM_KIND_ANALYSIS_NODES "$analysis_nodes" '^[1-9][0-9]*$' "a number of nodes"
  valid ABOM_KIND_SYSTEM_CPU "$system_cpu" '^[1-9][0-9]*$' "a number of CPUs"
  valid ABOM_KIND_SYSTEM_MEMORY "$system_memory" '^[1-9][0-9]*$' "a number of GiB"
  valid ABOM_KIND_MAX_PODS "$max_pods" '^[1-9][0-9]*$' "a number of pods"
  valid ABOM_KIND_EVENT_TTL "$event_ttl" '^[1-9][0-9]*[smh]$' "a duration such as 30m"
  read -r cpus bytes < <(docker info --format '{{.NCPU}} {{.MemTotal}}')
  gib=$((bytes / 1024 / 1024 / 1024))
  local left_cpu=$((cpus - plane_cpu - system_cpu)) left_memory=$((gib - plane_memory - system_memory - 2))
  [ "$left_cpu" -ge "$analysis_nodes" ] && [ "$left_memory" -ge "$analysis_nodes" ] ||
    die "a VM of $cpus CPUs and $gib GiB leaves nothing for $analysis_nodes analysis nodes beside a system node of" \
      "$system_cpu CPUs and $system_memory GiB; set ABOM_KIND_SYSTEM_CPU, ABOM_KIND_SYSTEM_MEMORY or ABOM_KIND_ANALYSIS_NODES"
  local node_cpu=$((left_cpu / analysis_nodes)) node_memory=$((left_memory / analysis_nodes))
  reserve() {
    printf -- '- |\n    kind: %s\n    nodeRegistration:\n      kubeletExtraArgs:\n        - {name: system-reserved, value: "cpu=%s,memory=%sGi"}\n%s' \
      "$1" "$((cpus - $2))" "$((gib - $3))" "${4:-}"
  }
  mkdir -p "$(dirname "$config")"
  {
    printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nname: %s\nnodes:\n' "$cluster"
    printf '  - role: control-plane\n    kubeadmConfigPatches:\n'
    reserve InitConfiguration "$plane_cpu" "$plane_memory" | sed 's/^/      /'
    printf '      - |\n        kind: ClusterConfiguration\n        apiServer:\n          extraArgs:\n            - {name: event-ttl, value: "%s"}\n' "$event_ttl"
    printf '  - role: worker\n    labels: {abom.github.com/nodes: system}\n    kubeadmConfigPatches:\n'
    reserve JoinConfiguration "$system_cpu" "$system_memory" | sed 's/^/      /'
    for _ in $(seq 1 "$analysis_nodes"); do
      printf '  - role: worker\n    labels: {abom.github.com/nodes: analysis}\n    kubeadmConfigPatches:\n'
      reserve JoinConfiguration "$node_cpu" "$node_memory" \
        "$(printf '        - {name: max-pods, value: "%s"}\n      taints: [{key: abom.github.com/analysis, effect: NoSchedule}]' "$max_pods")"$'\n' |
        sed 's/^/      /'
    done
  } >"$config"
  kind create cluster --config "$config"
}

cluster
[ "${1:-}" != cluster ] || exit 0

# Tagged by content, so the chart rolls the coordinator when the image changed and only then. The
# image an authoring session's agent runs is the same build with its tools, and the chart names it
# by the same tag with -authoring.
built codeql-abom ""
docker build -f infra/docker/Dockerfile --target authoring -t "codeql-abom:$tag-authoring" .
kind load docker-image "codeql-abom:$tag-authoring" --name "$cluster"

helm repo add jetstack https://charts.jetstack.io --force-update >/dev/null
helm repo add metrics-server https://kubernetes-sigs.github.io/metrics-server/ --force-update >/dev/null
h upgrade --install metrics-server metrics-server/metrics-server -n kube-system --version 3.14.0 \
  --set "args={--kubelet-insecure-tls}" --wait

# The default approver is off so csi-driver-spiffe alone approves workload certificates. Only the CA
# issuer signs workload certificates; every other issuer's controller would report each attempt's
# request as waiting for approval. The self-signed one stays: trust-manager's webhook certificate comes
# from a self-signed Issuer, and without it a new cluster's trust-manager never starts.
h upgrade --install cert-manager jetstack/cert-manager -n cert-manager --create-namespace --version v1.21.3 \
  --set crds.enabled=true --wait --set "extraArgs={--controllers=*\,-certificaterequests-approver\,-certificaterequests-issuer-acme\,-certificaterequests-issuer-vault\,-certificaterequests-issuer-venafi}"

if ! k -n cert-manager get secret csi-driver-spiffe-ca >/dev/null 2>&1; then
  ca=$(mktemp -d)
  trap 'rm -rf "$ca"' EXIT
  openssl ecparam -name prime256v1 -genkey -noout -out "$ca/ca.key"
  openssl req -x509 -new -key "$ca/ca.key" -sha256 -days 30 -subj "/CN=abom kind SPIFFE CA" \
    -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" -out "$ca/ca.crt"
  k -n cert-manager create secret tls csi-driver-spiffe-ca --cert="$ca/ca.crt" --key="$ca/ca.key"
fi

# Kind only: with the default approver off, trust-manager's own webhook certificate waits for
# approval, and this approves it by hand. A real cluster runs approver-policy instead.
h upgrade --install trust-manager jetstack/trust-manager -n cert-manager --version v0.26.0
for _ in $(seq 1 60); do
  pending=$(k -n cert-manager get certificaterequests \
    -o jsonpath='{range .items[?(@.spec.issuerRef.name=="trust-manager")]}{.metadata.name}{" "}{.status.conditions}{"\n"}{end}' |
    awk 'NF == 1 {print $1}')
  for name in $pending; do
    k -n cert-manager patch certificaterequest "$name" --subresource=status --type=merge -p \
      '{"status":{"conditions":[{"type":"Approved","status":"True","reason":"KindSetup","message":"approved for the kind test cluster","lastTransitionTime":"'"$(date -u +%Y-%m-%dT%H:%M:%SZ)"'"}]}}' >/dev/null
  done
  k -n cert-manager rollout status deploy/trust-manager --timeout=5s >/dev/null 2>&1 && break
  sleep 5
done
k -n cert-manager rollout status deploy/trust-manager --timeout=120s

# The webhook takes requests a little after its Deployment reports ready.
for _ in $(seq 1 30); do k apply -f "$here/spiffe.yaml" >/dev/null 2>&1 && break; sleep 2; done
k apply -f "$here/spiffe.yaml"
h upgrade --install csi-driver-spiffe jetstack/cert-manager-csi-driver-spiffe -n cert-manager --version v0.15.1 \
  -f "$here/spiffe-values.yaml" --wait

# Each password is made on the first run and kept only in the cluster: PostgreSQL keeps the password it
# first started with, and RustFS its root key, so a rerun reads each back.
kept() { k -n abom-deps get secret "$1" -o "jsonpath={.data.$2}" 2>/dev/null | openssl base64 -d -A || true; }
pg_password=$(kept postgres POSTGRES_PASSWORD)
[ -n "$pg_password" ] || pg_password=$(openssl rand -hex 24)
secret=$(kept s3 RUSTFS_SECRET_KEY)
[ -n "$secret" ] || secret=$(openssl rand -hex 24)
# Each worker pool reads and writes the object store as a RustFS user of its own, abom-<pool>, which
# mkbucket confines to that pool's attempts; its secret key is kept under the pool's name in capitals.
pools=(discovery qlaas-test qlaas-run authoring)
pool_keys=()
for pool in "${pools[@]}"; do
  name=$(tr 'a-z-' 'A-Z_' <<<"$pool")
  key=$(kept s3-pools "$name")
  [ -n "$key" ] || key=$(openssl rand -hex 20)
  pool_keys+=("$name=$key")
done

k create namespace abom-deps --dry-run=client -o yaml | apply
# From a file descriptor, so no password is on a command line.
k -n abom-deps create secret generic postgres --dry-run=client -o yaml \
  --from-env-file=<(printf 'POSTGRES_USER=abom\nPOSTGRES_PASSWORD=%s\nPOSTGRES_DB=abom\n' "$pg_password") | apply
k -n abom-deps create secret generic s3 --dry-run=client -o yaml \
  --from-literal=RUSTFS_ACCESS_KEY=abom --from-literal=RUSTFS_SECRET_KEY="$secret" | apply
k -n abom-deps create secret generic s3-pools --dry-run=client -o yaml \
  --from-env-file=<(printf '%s\n' "${pool_keys[@]}") | apply
k apply -f "$here/deps.yaml"
k -n abom-deps rollout status deploy/postgres --timeout=300s
k -n abom-deps rollout status deploy/s3 --timeout=300s
k -n abom-deps exec deploy/postgres -- psql -U abom -d abom -c 'CREATE EXTENSION IF NOT EXISTS pg_stat_statements;' >/dev/null
k -n abom-deps delete job mkbucket --ignore-not-found >/dev/null
k apply -f "$here/mkbucket.yaml"
k -n abom-deps wait --for=condition=complete job/mkbucket --timeout=300s >/dev/null

k create namespace abom --dry-run=client -o yaml | apply
k label namespace abom abom.github.com/spiffe-roots=true pod-security.kubernetes.io/enforce=restricted \
  --overwrite >/dev/null
# Put together from parts: written out whole, even a template reads as a credential to secret scanning.
login="abom:$pg_password"
k -n abom create secret generic abom-database --dry-run=client -o yaml \
  --from-env-file=<(printf 'DATABASE_URL=postgres://%s@postgres.abom-deps:5432/abom?sslmode=disable\n' "$login") | apply
k -n abom create secret generic abom-s3 --dry-run=client -o yaml \
  --from-literal=AWS_ACCESS_KEY_ID=abom --from-literal=AWS_SECRET_ACCESS_KEY="$secret" | apply
for i in "${!pools[@]}"; do
  k -n abom create secret generic "abom-s3-${pools[$i]}" --dry-run=client -o yaml --from-env-file=<(
    printf 'AWS_ACCESS_KEY_ID=abom-%s\nAWS_SECRET_ACCESS_KEY=%s\n' "${pools[$i]}" "${pool_keys[$i]#*=}") | apply
done

chart=(-f "$here/values.yaml" --set image.repository=codeql-abom --set-string image.tag="$tag")
read -ra layers <<<"${ABOM_KIND_VALUES:-}"
for layer in ${layers[@]+"${layers[@]}"}; do chart+=(-f "$layer"); done
# Only what you set is passed, so values.yaml holds every default once.
if [ -n "${ABOM_KIND_CONCURRENCY:-}" ]; then
  valid ABOM_KIND_CONCURRENCY "$ABOM_KIND_CONCURRENCY" '^[1-9][0-9]*$' "a number of Jobs"
  chart+=(--set coordinator.concurrency="$ABOM_KIND_CONCURRENCY")
fi
if [ -n "${ABOM_KIND_WORKER_CPU:-}" ]; then
  valid ABOM_KIND_WORKER_CPU "$ABOM_KIND_WORKER_CPU" '^[0-9]+(\.[0-9]+|m)?$' "a CPU quantity"
  chart+=(--set-string workers.discovery.cpu="$ABOM_KIND_WORKER_CPU")
fi
if [ -n "${ABOM_KIND_WORKER_CPU_LIMIT:-}" ]; then
  valid ABOM_KIND_WORKER_CPU_LIMIT "$ABOM_KIND_WORKER_CPU_LIMIT" '^[0-9]+(\.[0-9]+|m)?$' "a CPU quantity"
  chart+=(--set-string workers.discovery.cpuLimit="$ABOM_KIND_WORKER_CPU_LIMIT")
fi
if [ -n "${ABOM_KIND_WORKER_MEMORY:-}" ]; then
  valid ABOM_KIND_WORKER_MEMORY "$ABOM_KIND_WORKER_MEMORY" '^[0-9]+(Mi|Gi)$' "a memory quantity such as 2Gi"
  chart+=(--set-string workers.discovery.memory="$ABOM_KIND_WORKER_MEMORY")
fi
if [ -f "$app_dir/app.json" ]; then
  k -n abom create secret generic abom-github-app --dry-run=client -o yaml \
    --from-file="$app_dir/app.json" --from-file="$app_dir/private-key.pem" --from-file="$app_dir/webhook-secret" | apply
  chart+=(--set githubApp.secretName=abom-github-app)
fi
if [ -f "$home_dir/app.json" ]; then
  home_files=(--from-file="$home_dir/app.json" --from-file="$home_dir/private-key.pem" --from-file="$home_dir/webhook-secret")
  # GitHub sign-in reads the client secret app create --home kept, from the home App's own Secret.
  if [ -f "$home_dir/client-secret" ]; then
    home_files+=(--from-file="$home_dir/client-secret")
  fi
  k -n abom create secret generic abom-home-app --dry-run=client -o yaml "${home_files[@]}" | apply
  chart+=(--set homeApp.secretName=abom-home-app)
fi

h upgrade --install abom infra/k8s/helm/codeql-abom -n abom "${chart[@]}"
k -n abom rollout status deploy/abom-coordinator --timeout=300s

cat <<EOT
ABOM is up as codeql-abom:$tag. Reach it with:
  kubectl --context $context -n abom port-forward svc/abom 8080:8080
then open http://127.0.0.1:8080 (controls need a loopback Host, which the port-forward gives).
EOT
