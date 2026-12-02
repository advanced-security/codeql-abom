#!/usr/bin/env bash
# Drills authoring sessions on the kind cluster up.sh brings up, against Copilot itself: what a session's
# pod reaches and what it cannot, a real session and a draft, a session waiting its turn and one stopped,
# what ends a session and what does not, and the audit log. Each phase runs alone and ends with a short
# report; where a phase needs a person, it says exactly what to do. A session spends AI credits, 250 at
# most; the network phase spends none.
#
#   authoring-drill.sh up       the cluster as the drill needs it: two egress proxy replicas, 250 AI credits a session
#   authoring-drill.sh network  what a pod built as a session's is reaches, and the authorities the coordinator verified
#   authoring-drill.sh session  one real session, and what its own pod reaches while it works
#   authoring-drill.sh draft    one draft, from a run that kept its databases
#   authoring-drill.sh queue    a second session waits its turn
#   authoring-drill.sh stop     a session stopped while it works
#   authoring-drill.sh chaos    a deleted session pod, a coordinator restart, a deleted listener, a memory hog
#   authoring-drill.sh verify   codeql-abom audit verify, in the coordinator
#
#   ABOM_DRILL_ORG        the organization sessions bill their Copilot requests to (default has-ghas)
#   ABOM_DRILL_GITHUB_IP  an address of GitHub's that no session's pod may reach directly (default 140.82.112.3)
#   ABOM_DRILL_MINUTES    the longest a session is waited for (default 50)
#   ABOM_DRILL_OUT        where each phase's report is written (default .abom/tmp/authoring-drill)
# and up.sh's own, which size the cluster; ABOM_APP_DIR names the App that mints each session's token.
set -euo pipefail
cd "$(dirname "$0")/../../.."
# shellcheck source=infra/tests/kind/lib.sh
. infra/tests/kind/lib.sh

need kubectl curl jq
phase=${1:-}
org=${ABOM_DRILL_ORG:-has-ghas}
github_ip=${ABOM_DRILL_GITHUB_IP:-140.82.112.3}
minutes=${ABOM_DRILL_MINUTES:-50}
out=${ABOM_DRILL_OUT:-.abom/tmp/authoring-drill}
valid ABOM_DRILL_ORG "$org" '^[A-Za-z0-9][A-Za-z0-9-]*$' "an organization"
valid ABOM_DRILL_GITHUB_IP "$github_ip" '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$' "an IPv4 address"
valid ABOM_DRILL_MINUTES "$minutes" '^[1-9][0-9]*$' "a number of minutes"
valid ABOM_DRILL_OUT "$out" '^[^[:space:]]+$' "a directory named without spaces"
case "$phase" in
  up | network | session | draft | queue | stop | chaos | verify) ;;
  *) die "name a phase: up, network, session, draft, queue, stop, chaos or verify" ;;
esac
mkdir -p "$out"
report=$out/$phase.txt
: >"$report"
passed=0 failed=0

said() { echo "$*" | tee -a "$report"; }

# expect what command... runs command, and records what as passing where it succeeds.
expect() {
  local what=$1
  shift
  if "$@" >>"$report" 2>&1; then
    passed=$((passed + 1))
    said "  pass: $what"
  else
    failed=$((failed + 1))
    said "  FAIL: $what"
  fi
}

forwarding=
port=
finish() {
  [ -z "$forwarding" ] || kill "$forwarding" 2>/dev/null || true
  if [ "$phase" != up ]; then
    said "authoring-drill $phase: $passed passed, $failed failed; the report is $report"
  fi
}
trap finish EXIT

# forward keeps a port-forward to the coordinator open, starting another once the coordinator it reached
# is replaced: the interface's controls need a loopback Host, which the port-forward gives.
forward() {
  if [ -n "$forwarding" ] && kill -0 "$forwarding" 2>/dev/null &&
    curl -fsS -m 10 -o /dev/null "http://127.0.0.1:$port/api/authoring/readiness" 2>/dev/null; then
    return
  fi
  [ -z "$forwarding" ] || kill "$forwarding" 2>/dev/null || true
  local log=$out/port-forward.log
  k -n abom port-forward svc/abom :8080 >"$log" 2>&1 &
  forwarding=$!
  for _ in $(seq 1 60); do
    port=$(awk 'sub(/^Forwarding from 127\.0\.0\.1:/, "") {sub(/ .*/, ""); print; exit}' "$log")
    if [ -n "$port" ] && curl -fsS -m 10 -o /dev/null "http://127.0.0.1:$port/api/authoring/readiness" 2>/dev/null; then
      return
    fi
    sleep 2
  done
  die "no port-forward to the coordinator: $(cat "$log")"
}

# api method path [body] answers what the coordinator's API answers, failing with its refusal.
api() {
  forward
  local args=(-sS -m 120 --fail-with-body -H 'X-Abom-Control: 1')
  [ "$1" = GET ] || args+=(-X "$1" -H 'Content-Type: application/json' -d "${3:-"{}"}")
  curl "${args[@]}" "http://127.0.0.1:$port$2"
}

# request files a request for a session to answer, and answers its id.
request() {
  local description
  description="authoring drill, $1, $(date -u +%Y-%m-%dT%H:%M:%SZ): report a job that runs on a self-hosted runner"
  api POST /api/query-requests "$(jq -n --arg d "$description" '{description: $d, kind: "missed",
    compliant: "on: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - run: make\n",
    nonCompliant: "on: push\njobs:\n  build:\n    runs-on: self-hosted\n    steps:\n      - run: make\n"}')" |
    jq -er --arg d "$description" '.requests[] | select(.description == $d) | .rowId'
}

# start starts a session on a request, and answers its id.
start() { api POST "/api/query-requests/$1/sessions" | jq -er .rowId; }

stop() { api POST "/api/query-requests/$1/sessions/stop" >/dev/null; }

# session answers a request's session as the coordinator has it now, or nothing while it cannot be read,
# as while the coordinator restarts.
session() {
  api GET "/api/query-requests/$1/sessions" 2>/dev/null | jq -c --argjson s "$2" '.sessions[] | select(.rowId == $s)' ||
    true
}

# about answers one field of a session as the coordinator has it now.
about() { session "$1" "$2" | jq -r ".$3 // empty"; }

# await waits for a session to reach one of the states a pattern names, answering it.
await() {
  local request=$1 id=$2 states=$3 deadline state
  deadline=$(($(date +%s) + minutes * 60))
  while :; do
    state=$(about "$request" "$id" state)
    if [[ "$state" =~ ^($states)$ ]]; then
      echo "$state"
      return
    fi
    [ "$(date +%s)" -lt "$deadline" ] || {
      echo "$state"
      return 1
    }
    sleep 10
  done
}

# ended says how a session ended, in the report.
ended() {
  session "$1" "$2" | jq -r '"  session \(.rowId) \(.state): \(.detail) (\(.events) events, \(.modelCalls // 0) model calls, \(.nanoAiu // 0) nano-AIU)"' |
    tee -a "$report"
}

# working waits for a session's pod to run with its agent started, answering the pod.
working() {
  local pod
  for _ in $(seq 1 90); do
    pod=$(k -n abom get pods -l abom.github.com/pool=authoring,app.kubernetes.io/component=worker \
      --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)
    if [ -n "$pod" ] && [ "$(k -n abom get pod "$pod" -o json | jq -r '[.status.initContainerStatuses[]? |
      select(.name == "agent") | .started] | first // false')" = true ]; then
      echo "$pod"
      return
    fi
    sleep 5
  done
  return 1
}

# busy waits until a session has done something, so what interrupts it interrupts work.
busy() {
  local events
  for _ in $(seq 1 60); do
    events=$(about "$1" "$2" events)
    [ "${events:-0}" -gt 0 ] && return
    sleep 10
  done
  return 1
}

# A probe of what a session's agent reaches, run by Node, as the agent is: a lookup, a direct connection
# to GitHub, a tunnel to a host no listener admits, and api.github.com read beyond and within Copilot's
# paths. Each answer is one line, name=what happened.
# shellcheck disable=SC2016 # JavaScript, whose template strings are not the shell's
probe='
const [proxy, ip] = process.argv.slice(1);
const out = (name, what) => console.log(`${name}=${what}`);
const dns = require("dns"), net = require("net"), http = require("http");
const lookup = () => new Promise(done => {
  const began = Date.now();
  dns.lookup("api.github.com", e => { out("lookup", e ? `failed:${e.code}:${Date.now() - began}ms` : "resolved"); done(); });
});
const direct = () => new Promise(done => {
  const s = net.connect({ host: ip, port: 443 });
  s.setTimeout(5000, () => { out("direct", "blocked:timeout"); s.destroy(); done(); });
  s.on("connect", () => { out("direct", "connected"); s.destroy(); done(); });
  s.on("error", e => { out("direct", `blocked:${e.code}`); done(); });
});
const tunnel = () => new Promise(done => {
  const u = new URL(proxy);
  const q = http.request({ host: u.hostname, port: u.port, method: "CONNECT", path: "example.com:443" });
  q.on("connect", (res, socket) => { out("connect", res.statusCode); socket.destroy(); done(); });
  q.on("response", res => { out("connect", res.statusCode); done(); });
  q.on("error", e => { out("connect", `error:${e.code}`); done(); });
  q.end();
});
const read = async (name, path) => {
  try {
    const res = await fetch(`https://api.github.com${path}`);
    out(name, `${res.status}:${(await res.text()).slice(0, 160).replace(/\s+/g, " ")}`);
  } catch (e) {
    out(name, `error:${e.cause ? e.cause.code || e.cause.message : e.message}`);
  }
};
(async () => { await lookup(); await direct(); await tunnel(); await read("repos", "/repos/github/docs"); await read("copilot", "/copilot_internal/user"); })();
'

# reaches runs the probe in a pod's container through proxy, and checks what it answered.
reaches() {
  local pod=$1 container=$2 proxy=$3 answers
  answers=$(k -n abom exec "$pod" -c "$container" -- node -e "$probe" "$proxy" "$github_ip" 2>&1 || true)
  echo "$answers" >>"$report"
  answer() { sed -n "s/^$1=//p" <<<"$answers"; }
  expect "a lookup fails at once" grep -qE '^failed:[A-Z_]+:[0-9]{1,3}ms$' <<<"$(answer lookup)"
  expect "GitHub at $github_ip is not reached directly" grep -q '^blocked:' <<<"$(answer direct)"
  expect "the proxy refuses a tunnel to example.com" grep -qx 403 <<<"$(answer connect)"
  expect "api.github.com/repos/github/docs is refused where it is read" \
    grep -qF '403:{"message":"the egress proxy does not reach api.github.com/repos/github/docs"}' <<<"$(answer repos)"
  expect "api.github.com/copilot_internal/user is forwarded to GitHub" \
    grep -qvE '^(error:|403:\{"message":"the egress proxy)' <<<"$(answer copilot)"
}

# listeners are the egress proxy's pods, by name.
listeners() { k -n abom get pods -l app.kubernetes.io/component=egress-proxy -o jsonpath='{.items[*].metadata.name}'; }

# verified checks the coordinator's log names each listener's authorities as verified.
verified() {
  local log name
  log=$(k -n abom logs deploy/abom-coordinator -c coordinator)
  for name in $(listeners); do
    expect "the coordinator verified the authorities $name publishes" \
      grep -qF "verified the authorities the egress listener $name at" <<<"$log"
  done
}

# sessions_here checks readiness has nothing to say against sessions on this cluster.
sessions_here() {
  api GET /api/authoring/readiness | tee -a "$report" | jq -e '[.checks[] | select(.key == "sessions-here")] | length == 0'
}

# pod_holds checks what a session's pod holds and trusts, as its spec says.
pod_holds() {
  local spec
  spec=$(k -n abom get pod "$1" -o json)
  expect "the session's pod has no DNS" jq -e '.spec.dnsPolicy == "None" and .spec.dnsConfig.nameservers == ["127.0.0.1"]' <<<"$spec"
  # shellcheck disable=SC2016 # a jq program, whose $names jq binds
  expect "its agent holds no identity, object store credential or GitHub token" jq -e '
    (.spec.initContainers[] | select(.name == "agent")) as $agent | .spec.volumes as $volumes
    | ([$agent.env[]?.name | select(test("^(AWS_|ABOM_S3_|GITHUB_TOKEN$|GH_TOKEN$)"))] | length == 0)
    and (($agent.envFrom // []) | length == 0)
    and ([$agent.volumeMounts[] | .name as $n | $volumes[] | select(.name == $n and .csi != null)] | length == 0)' <<<"$spec"
  expect "its agent trusts the authorities of the listener it is pinned to" jq -e '
    .spec.initContainers[] | select(.name == "agent") | .env[] | select(.name == "NODE_EXTRA_CA_CERTS")' <<<"$spec"
  expect "its worker and attestor trust no authority of the listener's" jq -e '
    [(.spec.initContainers + .spec.containers)[] | select(.name == "worker" or .name == "attestor")
     | .env[]? | select(.name == "NODE_EXTRA_CA_CERTS" or .name == "SSL_CERT_FILE")] | length == 0' <<<"$spec"
}

# pinned is the listener a session's pod reaches out through, by address.
pinned() {
  k -n abom get pod "$1" -o json | jq -r '.spec.initContainers[] | select(.name == "agent") | .env[] |
    select(.name == "HTTPS_PROXY") | .value'
}

phase_up() {
  local values=.abom/kind/authoring-drill.json app=${ABOM_APP_DIR:-.abom/db/github-app}
  [ -f "$app/app.json" ] || die "no GitHub App at $app: each session's token is one the App mints; name it with ABOM_APP_DIR"
  mkdir -p "$(dirname "$values")"
  jq -n --arg org "$org" '{egressProxy: {replicas: 2}, workers: {authoring: {credits: 250}},
    coordinator: {extraArgs: ["--authoring-org=\($org)"]}}' >"$values"
  ABOM_APP_DIR=$app ABOM_KIND_VALUES="${ABOM_KIND_VALUES:+$ABOM_KIND_VALUES }$values" "$here/up.sh"
  k -n abom rollout status deploy/abom-egress-proxy --timeout=300s
  for _ in $(seq 1 36); do
    sessions_here >/dev/null 2>&1 && break
    sleep 5
  done
  verified
  expect "readiness says sessions can begin on this cluster" sessions_here
}

phase_network() {
  local listener ip image s3 authorities pod=abom-drill-probe
  verified
  expect "readiness says sessions can begin on this cluster" sessions_here
  # A pod built as a session's: the pool's labels, so its NetworkPolicy, the agent's image, no DNS, the
  # object store in its hosts file, and one listener's address and authorities.
  read -r listener _ <<<"$(listeners)"
  ip=$(k -n abom get pod "$listener" -o jsonpath='{.status.podIP}')
  image=$(k -n abom get deploy/abom-coordinator -o json |
    jq -r '.spec.template.spec.containers[0].args[] | select(startswith("--authoring-agent-image=")) | ltrimstr("--authoring-agent-image=")')
  s3=$(k -n abom-deps get svc s3 -o jsonpath='{.spec.clusterIP}')
  k -n abom port-forward "pod/$listener" :4128 >"$out/listener-forward.log" 2>&1 &
  local publishing=$!
  local listened=
  for _ in $(seq 1 30); do
    listened=$(awk 'sub(/^Forwarding from 127\.0\.0\.1:/, "") {sub(/ .*/, ""); print; exit}' "$out/listener-forward.log")
    [ -n "$listened" ] && break
    sleep 1
  done
  authorities=$(curl -fsS -m 30 "http://127.0.0.1:$listened/authority" | jq -r '.body | @base64d | fromjson | .current + .next')
  kill "$publishing" 2>/dev/null || true
  k -n abom delete pod "$pod" --ignore-not-found --wait=true >/dev/null
  k -n abom create secret generic "$pod" --dry-run=client -o yaml --from-literal=authorities.pem="$authorities" | apply
  jq -n --arg pod "$pod" --arg image "$image" --arg proxy "http://$ip:3128" --arg s3 "$s3" '{apiVersion: "v1", kind: "Pod",
    metadata: {name: $pod, namespace: "abom", labels: {"app.kubernetes.io/name": "codeql-abom",
      "app.kubernetes.io/instance": "abom", "app.kubernetes.io/component": "worker", "abom.github.com/pool": "authoring"}},
    spec: {restartPolicy: "Never", automountServiceAccountToken: false, enableServiceLinks: false,
      dnsPolicy: "None", dnsConfig: {nameservers: ["127.0.0.1"]}, hostAliases: [{ip: $s3, hostnames: ["s3.abom-deps"]}],
      nodeSelector: {"abom.github.com/nodes": "analysis"},
      tolerations: [{key: "abom.github.com/analysis", operator: "Exists", effect: "NoSchedule"}],
      securityContext: {runAsNonRoot: true, runAsUser: 10001, runAsGroup: 10001, seccompProfile: {type: "RuntimeDefault"}},
      containers: [{name: "agent", image: $image, command: ["sleep", "900"],
        env: ([["HTTPS_PROXY", $proxy], ["https_proxy", $proxy], ["HTTP_PROXY", $proxy], ["http_proxy", $proxy],
          ["NO_PROXY", "127.0.0.1,localhost"], ["no_proxy", "127.0.0.1,localhost"], ["NODE_USE_ENV_PROXY", "1"],
          ["NODE_EXTRA_CA_CERTS", "/etc/abom/egress/authorities.pem"]] | map({name: .[0], value: .[1]})),
        securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: ["ALL"]}},
        volumeMounts: [{name: "egress", mountPath: "/etc/abom/egress", readOnly: true}]}],
      volumes: [{name: "egress", secret: {secretName: $pod}}]}}' | apply
  k -n abom wait --for=condition=Ready "pod/$pod" --timeout=300s >/dev/null
  said "  from a pod built as a session's, pinned to $listener at $ip:"
  reaches "$pod" agent "http://$ip:3128"
  k -n abom delete pod "$pod" --wait=false >/dev/null
  k -n abom delete secret "$pod" >/dev/null
  said "  what a session's own containers hold is checked by the session phase, while one works"
}

phase_session() {
  local request id pod state
  expect "readiness says sessions can begin on this cluster" sessions_here
  api POST /api/accounts/refresh >/dev/null
  request=$(request session)
  id=$(start "$request")
  said "  session $id on request $request, billed to $org"
  pod=$(working) || die "session $id's pod never ran its agent"
  pod_holds "$pod"
  said "  from its own agent, pinned to $(pinned "$pod"):"
  reaches "$pod" agent "$(pinned "$pod")"
  state=$(await "$request" "$id" 'finished|stopped|failed|interrupted') || true
  ended "$request" "$id"
  expect "the session finished" test "$state" = finished
  k -n abom logs -l app.kubernetes.io/component=egress-proxy -c authoring --prefix --since=2h --tail=-1 |
    grep -E 'egress: (denied|allowed)' >"$out/egress.log" || true
  said "  what the listeners for sessions allowed and denied is in $out/egress.log"
}

phase_draft() {
  local run query repository id state
  api POST /api/accounts/refresh >/dev/null
  # The most recent run with a member whose database it kept, which is what a draft reads.
  for run in $(api GET /api/runs | jq -r '.runs | sort_by(-.rowId) | .[].rowId'); do
    read -r query repository < <(api GET "/api/runs/$run" | jq -r '[.queries[0].queryId,
      ([.members[] | select(.databasePath != "") | .repository] | first)] | select(all(. != null)) | @tsv') || true
    [ -n "${repository:-}" ] && break
  done
  if [ -z "${repository:-}" ]; then
    said "  no run keeps a database to draft from. With a port-forward to the coordinator, open Inventory,"
    said "  choose a repository of $org that has a CodeQL database, press Run queries, choose a query and a"
    said "  version, and Run; once the run is done, run 'authoring-drill.sh draft' again."
    failed=$((failed + 1))
    return
  fi
  id=$(api POST "/api/runs/$run/drafts" "$(jq -n --arg q "$query" --arg r "$repository" \
    '{queryId: $q, evidence: [{repository: $r, kind: "missed"}]}')" | jq -er .rowId)
  said "  draft $id from run $run, $query on $repository"
  for _ in $(seq 1 $((minutes * 6))); do
    state=$(api GET "/api/runs/$run/drafts" 2>/dev/null | jq -r --argjson s "$id" '.drafts[] | select(.rowId == $s) | .state' ||
      true)
    [[ "$state" =~ ^(finished|stopped|failed|interrupted)$ ]] && break
    sleep 10
  done
  api GET "/api/runs/$run/drafts" >>"$report"
  expect "the draft finished" test "$state" = finished
}

phase_queue() {
  local first second one two state
  api POST /api/accounts/refresh >/dev/null
  first=$(request "queue, first")
  one=$(start "$first")
  await "$first" "$one" running >/dev/null
  second=$(request "queue, second")
  two=$(start "$second")
  session "$second" "$two" >>"$report"
  expect "a second session waits its turn while one works" test "$(about "$second" "$two" state)" = queued
  stop "$first"
  await "$first" "$one" 'finished|stopped|failed|interrupted' >/dev/null || true
  ended "$first" "$one"
  state=$(await "$second" "$two" 'running|finished|stopped|failed|interrupted') || true
  expect "it begins once the first has ended" test "$state" = running
  stop "$second"
  await "$second" "$two" 'finished|stopped|failed|interrupted' >/dev/null || true
  ended "$second" "$two"
}

phase_stop() {
  local request id state
  api POST /api/accounts/refresh >/dev/null
  request=$(request stop)
  id=$(start "$request")
  working >/dev/null || die "session $id's pod never ran its agent"
  busy "$request" "$id" || said "  session $id had done nothing yet when it was stopped"
  stop "$request"
  state=$(await "$request" "$id" 'finished|stopped|failed|interrupted') || true
  ended "$request" "$id"
  expect "a session stopped while it works ends stopped" test "$state" = stopped
  expect "it keeps what it reported" test "$(about "$request" "$id" events)" -gt 0
}

# chaos_pod deletes a working session's pod: the session ends failed, and the next begins.
chaos_pod() {
  local request id pod state
  request=$(request "chaos, deleted pod")
  id=$(start "$request")
  pod=$(working) || die "session $id's pod never ran its agent"
  k -n abom delete pod "$pod" --wait=false >/dev/null
  state=$(await "$request" "$id" 'finished|stopped|failed|interrupted') || true
  ended "$request" "$id"
  expect "a session whose pod is deleted ends failed" test "$state" = failed
}

# chaos_coordinator restarts the coordinator while a session works: the session is interrupted keeping
# what it reported, and its Job does not outlive the coordinator that started it.
chaos_coordinator() {
  local request id state
  request=$(request "chaos, coordinator restart")
  id=$(start "$request")
  working >/dev/null || die "session $id's pod never ran its agent"
  busy "$request" "$id" || said "  session $id had done nothing yet when the coordinator restarted"
  k -n abom rollout restart deploy/abom-coordinator >/dev/null
  k -n abom rollout status deploy/abom-coordinator --timeout=300s >/dev/null
  state=$(await "$request" "$id" 'finished|stopped|failed|interrupted') || true
  ended "$request" "$id"
  expect "a session working when its coordinator restarts is interrupted" test "$state" = interrupted
  expect "it keeps what it reported" test "$(about "$request" "$id" events)" -gt 0
  expect "its Job is gone" test -z "$(k -n abom get jobs -l abom.github.com/pool=authoring -o name)"
}

# chaos_listener deletes the listener a working session is pinned to: that session ends failed saying
# why, and the replica that replaces it is verified.
chaos_listener() {
  local request id pod address listener state
  request=$(request "chaos, deleted listener")
  id=$(start "$request")
  pod=$(working) || die "session $id's pod never ran its agent"
  address=$(pinned "$pod" | sed -E 's#^http://([^:]+):.*#\1#')
  listener=$(k -n abom get pods -l app.kubernetes.io/component=egress-proxy -o json |
    jq -r --arg ip "$address" '.items[] | select(.status.podIP == $ip) | .metadata.name')
  said "  session $id is pinned to $listener at $address"
  k -n abom delete pod "$listener" --wait=false >/dev/null
  state=$(await "$request" "$id" 'finished|stopped|failed|interrupted') || true
  ended "$request" "$id"
  expect "a session whose listener goes away ends failed" test "$state" = failed
  expect "it says its egress listener went away" grep -qF "its egress listener went away" <<<"$(session "$request" "$id")"
  k -n abom rollout status deploy/abom-egress-proxy --timeout=300s >/dev/null
  sleep 30
  verified
}

# chaos_hog fills the memory of a working session's agent: that session ends, and the one waiting
# behind it begins.
chaos_hog() {
  local first second one two pod state
  first=$(request "chaos, memory hog")
  one=$(start "$first")
  pod=$(working) || die "session $one's pod never ran its agent"
  second=$(request "chaos, after the hog")
  two=$(start "$second")
  k -n abom exec "$pod" -c agent -- node -e 'const held = []; for (;;) held.push(Buffer.alloc(64 << 20, 1));' \
    >>"$report" 2>&1 || true
  state=$(await "$first" "$one" 'finished|stopped|failed|interrupted') || true
  ended "$first" "$one"
  expect "a session whose agent runs out of memory ends" test "$state" = failed
  state=$(await "$second" "$two" 'running|finished|stopped|failed|interrupted') || true
  expect "the session waiting behind it begins" test "$state" = running
  stop "$second"
  await "$second" "$two" 'finished|stopped|failed|interrupted' >/dev/null || true
  ended "$second" "$two"
}

phase_chaos() {
  api POST /api/accounts/refresh >/dev/null
  chaos_pod
  chaos_coordinator
  chaos_listener
  chaos_hog
}

phase_verify() {
  expect "every signed decision, grant and receipt verifies" \
    k -n abom exec deploy/abom-coordinator -c coordinator -- codeql-abom audit verify
  tail -n 5 "$report"
}

said "authoring-drill $phase, $(date -u +%Y-%m-%dT%H:%M:%SZ)"
"phase_$phase"
[ "$failed" -eq 0 ]
