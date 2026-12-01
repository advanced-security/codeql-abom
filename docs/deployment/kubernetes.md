# Deploy on Kubernetes

The Helm chart is [`infra/k8s/helm/codeql-abom`](../../infra/k8s/helm/codeql-abom). It runs on a local
kind cluster with `make kind-up`. [`infra/k8s/eks/values.yaml`](../../infra/k8s/eks/values.yaml) is
the Amazon EKS profile: it renders only once every `<...>` in it is filled in. No image is
published: build [`infra/docker/Dockerfile`](../../infra/docker/Dockerfile) and push it to your
registry.

## What runs

| Part | |
| --- | --- |
| Coordinator | One Deployment. It holds the database lease, signs every decision, serves the interface and API, and starts Jobs. It outranks Jobs for scheduling and eviction. |
| `discovery` Jobs | One per repository the crawl analyzes. |
| `qlaas-test` Jobs | One per Test of a query in your pack. |
| `qlaas-run` Jobs | One per repository a requested run holds no database for. |
| `authoring` Jobs | One per authoring session or draft, `workers.authoring.concurrency` at once (one by default), the rest waiting their turn. The worker runs beside the Copilot CLI, from the image built with `--target authoring`. Each is pinned to one replica of the egress proxy, which is the only way its agent reaches Copilot: see [how a session reaches Copilot](#how-a-session-reaches-copilot). |
| Attestor | One beside every Job's worker. It alone holds the attempt's grant, the decision bundle, the pool's SPIFFE identity, the attempt's own key and the object store's credentials; it reads only what the grant binds, signs each report and the result, and reads nothing the worker or an agent wrote. The worker reaches it over a socket only the two mount. |
| Egress proxy | One Deployment of `egressProxy.replicas` replicas (one by default), each with a listener for each pool: the only way out of a Job's pod. Each tunnels to the hosts its pool names in `egressProxy.allow`, at public addresses, and refuses and logs everything else; a pool naming none has no listener. The listener for sessions also reads `api.github.com`, with authorities it signs as the proxy's own SPIFFE identity. |
| PostgreSQL | `DATABASE_URL` in the `database.secretName` Secret. Only the coordinator holds it. |
| Object store | S3, or an S3-compatible store beside kind. Grants, packs and results pass through it. The coordinator's credentials (`objectStore.secretName`) reach no Job; on a store without per-pool roles, `objectStore.workerSecrets` names each pool's own. |
| Workload PKI | cert-manager, trust-manager and csi-driver-spiffe. Each pool runs as its own ServiceAccount and SPIFFE identity, and so does the egress proxy. Each attempt is lent a key of its own, named in its grant, and a report or result is accepted only signed by both its pool's identity and that key. |

Every pod runs as a non-root user with a read-only root filesystem, and none is handed the
namespace's Services in its environment. A Job writes only to its own
scratch volume and `/tmp`, so nothing an attempt does changes what the next one runs. The attestor
and the Copilot CLI run as native sidecars, so the chart needs Kubernetes 1.29 or later.

A Job's pod reaches DNS and its own pool's listener of the proxy, and whatever
`networkPolicy.workerEgress` adds, and nothing directly; an authoring session's pod reaches no DNS at
all. An object store at an `objectStore.endpoint` of its own is reached directly, as are the hosts
named in `egressProxy.direct`; on S3, every listener admits the bucket's own host, under its region's
partition (`amazonaws.com.cn` in China), and no other bucket's. With `objectStore.pathStyle`, or a
bucket whose name has a dot, S3 is reached at the region's host instead, which serves every bucket in
the region: the listeners admit that host, and only each pool's credentials confine it to its own
attempts.

A Job installs no pack. Your pack may lock only what the image holds: ABOM's own packs and the
libraries they lock, `codeql/actions-all` at ABOM's pin among them, which is all a pack ABOM
scaffolds locks. A Test of a pack that locks anything else, starting a run of a query in it, or
starting an agent session or draft on it, is refused before any Job starts, naming each pack the
image lacks at the version locked; to use one, build it into the image. The coordinator checks
against `--worker-package-cache`, by default its own package cache, which is the Jobs' because the
chart runs both from one image.

## How a session reaches Copilot

The Copilot CLI checks its token at `api.github.com/copilot_internal/`, and `api.github.com` serves
every repository API beside it, so a tunnel there would let an agent reach them all. The egress
proxy's listener for sessions reads that host instead: it forwards `GET` and `HEAD` under
`/copilot_internal/` and nothing else, and logs each request by method, host, path and status, never a
header or a query. It tunnels to Copilot's own hosts as every listener does.

- **Its authorities.** To read `api.github.com` the listener presents certificates from authorities it
  makes itself and holds only in memory. Each is a certificate authority that can sign only
  `api.github.com`, and for no IP address, signs nothing but certificates, and lives a day. The listener holds a current one,
  which signs, and the next; every eight hours the next takes over and another is made.
- **Its identity.** The egress proxy runs as its own ServiceAccount, `<release>-egress-proxy`, and
  csi-driver-spiffe mounts its SPIFFE identity, `spiffe://<trustDomain>/ns/<namespace>/sa/<release>-egress-proxy`,
  into the listener for sessions alone. The listener publishes both authorities beside its metrics,
  signed by that identity. The coordinator, told the identity by `--authoring-egress-service-account`,
  trusts a replica's authorities only once the signature, the identity's chain to the SPIFFE roots,
  and each authority's constraints, lifetime and validity check out, and reads them again only once
  they would have rotated. A replica's clock may be a minute either side of the coordinator's: one a
  little behind, still publishing its pair as the rotation it named passes, is read again a second
  later rather than refused, and the allowance lengthens no authority's life. csi-driver-spiffe's
  approver must admit that identity as it admits each pool's: the one kind runs approves the
  certificate a ServiceAccount asks for in its own name, and the chart lets `<release>-egress-proxy`
  ask, so kind needs nothing more. With approver-policy, or another approver, admit it beside the
  pools'.
- **Pinning.** As a session begins, it is pinned to the ready replica whose authorities verify and that
  holds the fewest sessions. Its worker, attestor and agent all reach out through that replica, by
  address. Only the agent trusts the replica's two authorities, read from the attempt's Secret through
  `NODE_EXTRA_CA_CERTS`; the worker and the attestor trust their image's roots alone, and no Secret,
  ConfigMap or variable holds an authority's key. Sessions spread over `egressProxy.replicas`.
- **How long a session may run.** A session trusts the pair it was given for at least eight hours, so
  `serve` refuses an `--authoring-worker-timeout` (`workers.authoring.timeout`) longer than that.
- **What ends a session.** A replica's authorities live only in its memory, so any rollout or restart
  of an authoring listener ends every session pinned to it, failed, saying its egress listener went
  away: a `helm upgrade` or `kubectl rollout restart` that replaces the proxy's pods, a crash, an
  eviction, a drain, or the loss of its node. Sessions pinned to other replicas go on, and new ones are
  pinned to replicas whose authorities verify. Until one does, Settings → *What agent sessions run on*
  says why, and Start and Draft are refused saying so. Sessions already waiting their turn wait on,
  each card saying why it cannot begin yet, and begin in their turn once a replica's authorities
  verify. Only a refusal that cannot clear while the coordinator runs, with no listener named or none
  it may watch, ends them, failed, saying why.
- **Drains.** With `egressProxy.replicas` above one, the chart adds a PodDisruptionBudget allowing one
  replica down at a time, so a node drain never takes every listener at once. A budget covers only
  voluntary disruptions such as drains: it holds back no rollout, crash or lost node, and a replica a
  drain does take still ends the sessions pinned to it.
- **No DNS.** A session's pod is given no DNS, with `127.0.0.1` as its only nameserver, so a lookup
  fails at once rather than being a way out the proxy never sees; its NetworkPolicy reaches no DNS
  either. It reaches its replica by address. The hosts every Job reaches directly, an object store at an
  `objectStore.endpoint` of its own and those in `egressProxy.direct`, the coordinator resolves as it
  launches the pod and writes into the pod's hosts file. Name them as hosts or addresses: a suffix
  resolves nothing for a session's pod. An S3 bucket's host is in every listener and is reached through
  it.

## On kind

`make kind-up` builds the image and brings up the cluster, its PKI, PostgreSQL, an object store and
the chart, and is safe to run again. The cluster is a control plane, a system node and analysis
nodes, sized by `ABOM_KIND_ANALYSIS_NODES`, `ABOM_KIND_SYSTEM_CPU`, `ABOM_KIND_SYSTEM_MEMORY`,
`ABOM_KIND_MAX_PODS` and `ABOM_KIND_EVENT_TTL`; on a machine too small for them it refuses and names
them. `ABOM_KIND_VALUES` layers values files over the kind profile. Each pool reads and writes the
object store as its own user, confined to its own attempts. Reach it with
`kubectl --context kind-abom -n abom port-forward svc/abom 8080:8080`; the port-forward gives the
loopback address controls require, and has to be restarted when the coordinator's pod is replaced.

To try sign-in, run the test issuer on this machine under the name both the pods and your browser
can reach. Pods resolve `host.docker.internal`; your browser has to be told it is `127.0.0.1`, for
example Chromium's `--host-resolver-rules="MAP host.docker.internal 127.0.0.1"`.

```bash
go run ./infra/tests/oidc-issuer --addr 127.0.0.1:9400 --issuer http://host.docker.internal:9400 \
  --person vera=ABOM.Viewer --person otto=ABOM.Operator
kubectl --context kind-abom -n abom create secret generic abom-oidc --from-literal=client-secret=kind-only
helm --kube-context kind-abom -n abom upgrade abom infra/k8s/helm/codeql-abom --reuse-values \
  --set signIn.mode=oidc --set signIn.issuer=http://host.docker.internal:9400 --set signIn.clientId=abom \
  --set signIn.clientSecretName=abom-oidc --set signIn.redirectUrl=http://127.0.0.1:8080/auth/callback
```

`infra/tests/kind/authoring-drill.sh` drills authoring sessions against Copilot itself, one phase at a
time, each ending with a short report in `.abom/tmp/authoring-drill`. `up` brings the cluster up with
two replicas of the egress proxy and sessions capped at 250 AI credits each, billed to the organization
`ABOM_DRILL_ORG` names (`has-ghas` by default), through the App in `ABOM_APP_DIR`. `network` spends no
credits: from a pod built as a session's, it checks that a lookup fails at once, that GitHub is not
reached directly, that the proxy refuses a tunnel to `example.com` and reading
`api.github.com/repos/github/docs` while it forwards `/copilot_internal/user`, and that the coordinator
verified each replica's authorities. `session` runs one real session, checking the same from its own
agent and what its containers hold and trust; `draft` drafts from a run that kept its databases, or
says how to make one; `queue`, `stop` and `chaos` show a session waiting its turn, a session stopped,
and what ends one: its pod deleted, the coordinator restarted, its egress replica deleted, its agent out
of memory. `verify` runs `codeql-abom audit verify` in the coordinator.

`make kind-up` turns sign-in off again. `infra/tests/kind/stress.sh` runs ABOM on a larger cluster
against a simulated enterprise, with Prometheus, Grafana and Tempo beside it; it needs `jq`. The
simulated world pushes each commit to the coordinator as its clock reaches it, and the run steps the
clock through `ABOM_STRESS_RAMP`, each step `ABOM_STRESS_STEP_MINUTES` long. `abom-sim report` writes
the summary, which names the first step whose changes arrived faster than they were analyzed, and
what was full then. It also says how far each repository's analysis stood behind the
commits made, timed from when each was made. Each run picks up the world's clock where the last one
left it; `ABOM_STRESS_FRESH=1` empties the store and starts over, so you can repeat a run. It is for
a machine with cores to spare.

## On EKS

Nothing here provisions for you; each step says what must exist, in whichever tool you use. The
placeholders are `<ACCOUNT_ID>`, `<REGION>`, `<CLUSTER>`, `<ECR_REPO>`, `<RDS_ENDPOINT>`,
`<BUCKET>`, `<KMS_KEY_ARN>`, `<HOST>` and `<ACM_CERT_ARN>`.

1. **Cluster.** Private node groups: a system group for the coordinator and its dependencies,
   labelled `abom.github.com/nodes=system`, and a worker group of the image's architecture,
   labelled `abom.github.com/nodes=analysis` and tainted `abom.github.com/analysis=true:NoSchedule`,
   as the profile's `placement` expects. Every Job tolerates that taint; nothing else does. The VPC CNI with network
   policy enabled, so the chart's NetworkPolicies are enforced. IMDSv2 with a hop limit of 1, so a
   pod cannot borrow its node's role.
2. **Image.** `docker buildx build --platform linux/<arch> -f infra/docker/Dockerfile`, pushed to
   `<ECR_REPO>`, and set `image.repository` and `image.tag`. Prefer the digest the push prints;
   `image.pullPolicy` applies to every Job as it does to the coordinator.
3. **Database.** RDS PostgreSQL 17 at `<RDS_ENDPOINT>`, private, with
   `sslmode=verify-full`. Put its URL in the `abom-database` Secret under `DATABASE_URL`; only the
   coordinator mounts it.
4. **Object store.** `<BUCKET>` with public access blocked, SSE-KMS, and a lifecycle rule
   expiring `attempts/` after a day. Set `objectStore.region`, `objectStore.bucket` and
   `objectStore.prefix`. Every attempt's objects live under `<prefix>attempts/<pool>/`, which is
   what confines a pool. Once an analysis's result has landed, the coordinator keeps its SARIF and
   the attestation that signed it under `<prefix>sarif/<pool>/`, which no lifecycle rule expires,
   records where each is beside the run, and deletes the attempt; what a refused or failed attempt
   left stays for the rule to expire, for diagnosis. The pack of your queries that a pool's Jobs
   read is kept under its `attempts/<pool>/packs/` too, and the coordinator writes it again every
   twelve hours, so a rule expiring after a day or more never takes one a grant still names.
5. **Decision key.** An asymmetric KMS key of spec `ECC_NIST_P256` for `SIGN_VERIFY`, named in
   `decisions.kmsKey` as `<KMS_KEY_ARN>`; ABOM calls it in the region the ARN names. Naming a new
   key rotates, as `ABOM_AUTHZ_KMS_KEY` in [configuration](configuration.md#paths-and-startup)
   describes. `audit rotate-key` refuses while a KMS key is named.
6. **Identities.** EKS Pod Identity associations, or IRSA with
   `serviceAccounts.<name>.annotations`. The egress proxy's ServiceAccount needs no role. The EKS profile lets a Job's attestor reach the Pod
   Identity agent at `169.254.170.23` on port 80, directly rather than through the proxy; the rest
   of `169.254.0.0/16`, the instance metadata service among it, stays refused. With IRSA, name
   `sts.<region>.amazonaws.com` (`.amazonaws.com.cn` in China) in `egressProxy.everyPool` instead. Each Job's pod asks the
   identity webhook to skip its worker and agent containers, so only the attestor is handed the
   role. One role each:
   - `abom-coordinator`: `s3:GetObject`, `s3:PutObject` and `s3:DeleteObject` on
     `<prefix>attempts/*`, `s3:PutObject` on `<prefix>sarif/*`, and `kms:Sign` and
     `kms:GetPublicKey` on the decision key, and nothing else.
   - `abom-worker-discovery`, `abom-worker-qlaas-test`, `abom-worker-qlaas-run` and
     `abom-worker-authoring`: the same two S3 actions on their own pool's prefix only,
     `<prefix>attempts/discovery/*`, `<prefix>attempts/qlaas-test/*`,
     `<prefix>attempts/qlaas-run/*` and `<prefix>attempts/authoring/*`, and no KMS.
7. **Workload PKI.** cert-manager with its default approver off, trust-manager, csi-driver-spiffe
   and approver-policy, which approves trust-manager's own certificate where kind approves it by
   hand. The CA `ClusterIssuer` and trust `Bundle` are those in
   [`infra/tests/kind/spiffe.yaml`](../../infra/tests/kind/spiffe.yaml). Label the namespace
   `abom.github.com/spiffe-roots=true` and `pod-security.kubernetes.io/enforce=restricted`.
   csi-driver-spiffe's node DaemonSet must tolerate the analysis group's
   `abom.github.com/analysis:NoSchedule` taint: every Job mounts its identity through it, and a
   node without the driver holds Jobs in `ContainerCreating` until their deadline. It must run on the
   system group too, for the egress proxy, and its approver must admit the egress proxy's identity
   (see [how a session reaches Copilot](#how-a-session-reaches-copilot)). Every Job
   requests a certificate, and each issuer's request controller reports every request it will not
   sign: where nothing else in the cluster uses them, turn off the ACME, Vault and Venafi ones
   (`--controllers=*,-certificaterequests-approver,-certificaterequests-issuer-acme,-certificaterequests-issuer-vault,-certificaterequests-issuer-venafi`),
   since each writes an event for every Job. Keep the self-signed one: trust-manager's webhook
   certificate is issued by a self-signed Issuer, and without that controller trust-manager never
   starts.
8. **Load balancer.** The AWS Load Balancer Controller, an ACM certificate `<ACM_CERT_ARN>` for
   `<HOST>`, and DNS for `<HOST>`. The profile's ingress is an internal ALB terminating TLS and
   health-checking `/healthz`; name its subnets in `networkPolicy.webFrom`. The chart refuses an
   ingress without sign-in, and one whose host is not the sign-in redirect's.
9. **Sign-in.** Either, as [configuration](configuration.md#sign-in) describes:
   - Entra ID: a web application with redirect URI `https://<HOST>/auth/callback` and the app roles
     configuration lists; its client secret in the `abom-oidc` Secret under `client-secret`;
     `signIn.mode: oidc`.
   - GitHub: `signIn.mode: github` through the reading App, with `https://<HOST>/auth/callback`
     added as a redirect URI in its settings, a client secret generated there in the Secret
     `signIn.clientSecretName` names, and `signIn.roleMap`.
10. **GitHub Apps.** The reading App's directory in the Secret `githubApp.secretName` names. A
    publisher for query exports, installed on its one repository, in `publisherApp.secretName`.
    An installation that has not approved what the App asks for, such as `members: read` for
    GitHub sign-in, is named by `codeql-abom app installations`.
11. **Install.** Copy the EKS profile, fill in every `<...>`, and
    `helm upgrade --install abom infra/k8s/helm/codeql-abom -n abom -f <your copy>`. Installing
    creates two cluster-wide PriorityClasses, which needs the right to, or `priority.create=false`.
12. **Monitoring**, if you want it. Amazon Managed Service for Prometheus or kube-prometheus-stack,
    named in `networkPolicy.scrapeFrom`. Where the Prometheus Operator's CRDs exist, the chart's
    ServiceMonitor scrapes the coordinator's probe port and each egress proxy listener. Its rules
    alert on coverage, and on changes that wait longer than `metrics.lagObjectiveSeconds` to be
    analyzed or that arrive faster than they are analyzed. `tracing.endpoint` names an OTLP/HTTP
    collector, such as Tempo, over https, or plain http only inside the cluster (`*.svc`), which receives a trace of each slow change and each discovery cycle.
    The dashboards in `infra/k8s/dashboards` read these series, for the namespace and release you
    pick. Every analysis is a pod of its own, so a stock kubelet and kube-state-metrics scrape adds
    about 350 series an analysis. Keep each container's CPU and working-set memory and each pod's
    phase, which the dashboards read, and drop the rest for pods named `abom-<pool>-<16 hex>`, as the
    kind harness's monitoring values do: about 9 series an analysis.

## Check it

What the kind cluster is drilled against, on EKS:

- The coordinator is ready and `/healthz` answers through the ALB.
- Signing in comes back to `https://<HOST>/`, and `/api/me` names you and your role.
- As a viewer, starting analysis is refused with the role it needs, and the refusal is in the log.
- The coordinator's log names the decision key and each pool's identity, and says it verified the
  authorities each egress proxy replica publishes.
- A discovery Job runs as `abom-worker-discovery`, and its pod cannot reach the coordinator's port
  or the instance metadata service.
- A discovery Job's worker container holds no AWS credential, variable or token file, and its
  attestor does.
- `kubectl -n abom exec deploy/abom-coordinator -- codeql-abom audit verify` verifies every signed
  decision, grant and receipt, reading the database and the trust bundle from the pod's
  environment.

## Size it

These figures come from kind, against simulated enterprises of up to 100,000 repositories
(`infra/tests/kind/stress.sh`, which reads no real repository).

- **A discovery Job** analyzes one repository on one thread, in 15–20 CPU-seconds, half of it the
  findings suites. CodeQL sizes its threads from the Job's CPU limit, so keep the limit at the
  request: uncapped, the same analysis spends 60% more. The chart gives each Job 1 CPU and 2Gi.
- **Memory is not where to save.** CodeQL is told three fifths of a Job's memory and refuses to start
  with less than 1075 MiB, so `serve` refuses a pool given under 1792Mi. Most analyses use a quarter
  of 2Gi, and a repository's database can need all of it. An attempt's peak memory counts its query
  server too, read from `memory.peak`, which needs Linux 5.19 or later.
- **Add nodes, not Jobs.** More Jobs than cores runs no more analyses an hour: each runs slower, on
  more CPU. Request what a Job may use.
- **The attestor** beside each worker uses a few millicores and under 20Mi. The chart requests 10m and
  32Mi (`workers.attestor`) and limits memory to 1Gi, room for the largest output it signs.
- **`coordinator.concurrency`** is how many Jobs run at once: give it the cores your analysis nodes
  offer. The chart's default is 12. One coordinator watches its Jobs rather than asking for each, so
  the cluster, not the client's request budget, bounds them. It consumes a result in about a quarter
  of a second; 80 Jobs on 24 cores ran about 4,000 analyses an hour, with the workers' CPU the limit.
- **The store's one writer is the next limit.** Each cycle's derivation of reach still reads the
  whole graph: about 4 seconds at 3,500 of 100,000 analyzed, and a full recompute about 9, holding the
  writer. Watch *Deriving reach, by step* in `infra/k8s/dashboards/abom-where-time-goes.json`.
- **The interface reads through connections of its own** ([`database.readPool`](configuration.md#the-read-pool)),
  so a write never holds a page back. A full recompute of reach waits nine times as long as the last
  one took.
- **GitHub's budget binds before the cluster does.** An installation's REST budget, 15,000 requests
  an hour on Enterprise Cloud, is spent at 4–5 requests an analysis and 2–3 reading a repository's
  setup and protected branches, so a first pass over a very large organization takes days of it.
  The analysis pool's `admit` stage shows the wait.
- **What each analysis leaves behind.** About 160 KB in the database; two objects in the object store,
  its SARIF and attestation, about 265 KB, with everything else the attempt wrote deleted as it lands;
  and 14 events in the API server, kept for its `--event-ttl`. Jobs, pods and their Secrets are
  deleted once they finish.
- **The object store** must survive a minute's absence: reads and writes of it wait that long before
  an attempt fails. One run beside the cluster keeps each object as a file, so give it memory for the
  attempts in flight, not for a day of them.

## Stop, restart and uninstall

A coordinator that stops deletes the Jobs it started, their Secrets with them, and one that starts
deletes any its predecessor left behind; what they were analyzing is asked again. An authoring
session working when its coordinator stops is interrupted, keeping what its worker had reported, and
one waiting its turn waits on. Stopping a session suspends its Job: the worker has its pod's grace
period to report, and what it changed lands. Any rollout or restart of the egress proxy, a
`helm upgrade` that changes its pods included, ends the sessions pinned to the replicas it replaces,
so make one while no session works. Discovery that was running is left paused unless
resume-on-start is on in Settings. `helm rollback` changes the image and not the database: an
earlier image starts against the schema a later one migrated to, since migrations only add, but
nothing promises it reads everything the later one wrote.

`helm uninstall` keeps the `abom-state` volume, which holds the decision key, so a reinstall in the
namespace verifies every decision already made. It leaves the Secrets you created and the
`abom-decision-trust` ConfigMap the coordinator publishes its public keys in. To remove ABOM
entirely, delete those and the volume as well.
