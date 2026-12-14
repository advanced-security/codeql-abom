package main

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/advanced-security/codeql-abom/internal/agentnet"
	"github.com/advanced-security/codeql-abom/internal/authoringpool"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/egress"
	"github.com/advanced-security/codeql-abom/internal/execution"
	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/runner"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/supervisor"
)

// executorConfig says where a batch's fetch and CodeQL work runs.
type executorConfig struct {
	mode           string
	namespace      string
	instance       string
	image          string
	pullPolicy     string
	trustDomain    string
	trustConfigMap string
	spiffeRoots    string
	priorityClass  string
	// analysis is the crawl's pool; tests and runs are the pools a query's own tests and requested runs
	// use, sized apart from it. authoring runs sessions, each a Job whose pod runs the Copilot CLI
	// beside the worker.
	analysis, tests, runs, authoring poolFlags
	// agentCommand starts the Copilot CLI in a session's pod, from agentImage; qlmcp is the command line
	// that starts ql-mcp there.
	agentCommand, agentImage, qlmcp string
	// egressServiceAccount is the ServiceAccount the authoring pool's listeners of the egress proxy run as,
	// whose SPIFFE identity signs the authorities they publish.
	egressServiceAccount string
	// noProxy are the hosts every pool's workers reach directly rather than through their proxy.
	noProxy string
	// placement is where every pool's Jobs run, as JSON naming a nodeSelector and tolerations.
	placement string
	// authority names the ConfigMap of a simulated GitHub's certificate authority, which every worker
	// then trusts alone.
	authority string
	// attestorCPU, attestorMemory and attestorMemoryLimit size the attestor beside every Job's worker.
	attestorCPU, attestorMemory, attestorMemoryLimit string
	// packages is the package cache a Job resolves your pack's dependencies from; empty checks nothing.
	packages string
}

// poolFlags size one pool's Jobs, as the flags named with prefix set them, and name the proxy they
// reach out through and the credentials its attestors reach the object store with.
type poolFlags struct {
	name, prefix string
	// what names one of the pool's Jobs in its flags' help.
	what           string
	serviceAccount string
	cpu, cpuLimit  string
	memory         string
	timeout        time.Duration
	proxy          string
	// proxyHelp says what proxy names where the pool reads it otherwise.
	proxyHelp string
	s3Secret  string
}

// register adds the pool's flags to fs, each defaulting to what p holds.
func (p *poolFlags) register(fs *flag.FlagSet) {
	f := func(name string) string { return p.prefix + name }
	fs.StringVar(&p.serviceAccount, f("service-account"), p.serviceAccount, "ServiceAccount "+p.what+" runs as")
	fs.StringVar(&p.cpu, f("cpu"), p.cpu, "CPU "+p.what+" requests")
	fs.StringVar(&p.cpuLimit, f("cpu-limit"), "", "CPU "+p.what+" may use (default: --"+f("cpu")+"; 0 for no limit)")
	fs.StringVar(&p.memory, f("memory"), p.memory, "memory "+p.what+" requests and is limited to")
	fs.DurationVar(&p.timeout, f("timeout"), p.timeout, "longest "+p.what+" may take, and its grant lasts")
	fs.StringVar(&p.proxy, f("egress-proxy"), "", cmp.Or(p.proxyHelp,
		"proxy, as a URL, the pool's Jobs reach out through (default: none, and each reaches out directly)"))
	fs.StringVar(&p.s3Secret, f("s3-secret"), "",
		"Secret holding the credentials the pool's attestors reach the object store with (default: the SDK's own chain)")
}

func addExecutorFlags(fs *flag.FlagSet) *executorConfig {
	c := &executorConfig{
		analysis: poolFlags{prefix: "worker-", what: "each analysis Job", serviceAccount: "abom-worker-discovery",
			cpu: "2", memory: "4Gi", timeout: time.Hour},
		tests: poolFlags{name: "qlaas-test", prefix: "test-worker-", what: "each Job running a query's tests",
			serviceAccount: "abom-worker-qlaas-test", cpu: "1", memory: "2Gi", timeout: 30 * time.Minute},
		runs: poolFlags{name: "qlaas-run", prefix: "run-worker-", what: "each Job analyzing a requested run's repository",
			serviceAccount: "abom-worker-qlaas-run", cpu: "2", memory: "4Gi", timeout: time.Hour},
		authoring: poolFlags{name: "authoring", prefix: "authoring-worker-",
			what: "each session's worker, and the Copilot CLI beside it,", serviceAccount: "abom-worker-authoring",
			cpu: "1", memory: "3Gi", timeout: time.Hour,
			proxyHelp: "the Service of the egress proxy's listeners for sessions, as http://<service>:<port> in the workers' " +
				"namespace; each session is pinned to one of its ready pods, by address (default: none, and every session is refused)"},
	}
	for _, p := range []*poolFlags{&c.analysis, &c.tests, &c.runs, &c.authoring} {
		p.register(fs)
	}
	fs.StringVar(&c.mode, "executor", "local", "where analysis runs: local, in this process, or kubernetes, as one Job per repository")
	fs.StringVar(&c.namespace, "worker-namespace", "", "namespace analysis Jobs run in (default: this pod's)")
	fs.StringVar(&c.instance, "worker-instance", "", "the release analysis Jobs are labeled with, so releases sharing a namespace reap only their own")
	fs.StringVar(&c.image, "worker-image", "", "image analysis Jobs run (default: $ABOM_WORKER_IMAGE)")
	c.image = os.Getenv("ABOM_WORKER_IMAGE")
	fs.StringVar(&c.pullPolicy, "worker-image-pull-policy", "",
		"when nodes pull --worker-image for every Job, and --authoring-agent-image for a session's: Always, IfNotPresent or Never "+
			"(default: Kubernetes' default for its tag)")
	fs.StringVar(&c.packages, "worker-package-cache", imagePackages(),
		"CodeQL package cache of --worker-image, the image's own by default, which every Job resolves your pack's dependencies "+
			"from and installs nothing into: a Test or run of your pack locking a pack not in it is refused; empty checks nothing")
	fs.StringVar(&c.analysis.name, "worker-pool", "discovery", "the worker pool analysis Jobs belong to")
	fs.StringVar(&c.trustDomain, "spiffe-trust-domain", "cluster.local", "SPIFFE trust domain workload identities are issued in")
	fs.StringVar(&c.trustConfigMap, "worker-trust-configmap", "abom-decision-trust", "ConfigMap this server publishes its decision bundle to")
	fs.StringVar(&c.spiffeRoots, "spiffe-roots", "/etc/abom/spiffe-roots/ca.crt", "CA certificates a worker's identity must chain to")
	fs.StringVar(&c.priorityClass, "worker-priority-class", "", "PriorityClass analysis Jobs run at, below the coordinator's")
	fs.StringVar(&c.agentCommand, "authoring-agent-command", "copilot",
		"command that starts the Copilot CLI in a session's pod")
	fs.StringVar(&c.agentImage, "authoring-agent-image", "",
		"image the Copilot CLI runs from in a session's pod (default: --worker-image)")
	fs.StringVar(&c.egressServiceAccount, "authoring-egress-service-account", "abom-egress-proxy",
		"ServiceAccount the egress proxy's listeners for sessions run as: only authorities its SPIFFE identity signs are trusted")
	fs.StringVar(&c.placement, "worker-placement", "",
		`where every Job runs, as JSON: {"nodeSelector":{...},"tolerations":[...]} (default: wherever there is room)`)
	fs.StringVar(&c.authority, "worker-authority", "",
		"ConfigMap holding ca.crt, a simulated GitHub's certificate authority, which every Job then trusts alone")
	// The chart states these too; keep the two the same.
	fs.StringVar(&c.attestorCPU, "attestor-cpu", "10m", "CPU the attestor beside every Job's worker requests")
	fs.StringVar(&c.attestorMemory, "attestor-memory", "32Mi", "memory the attestor beside every Job's worker requests")
	fs.StringVar(&c.attestorMemoryLimit, "attestor-memory-limit", "1Gi",
		"memory the attestor may use, room for the largest output it signs, such as a test database")
	fs.StringVar(&c.noProxy, "worker-no-proxy", "",
		"comma-separated hosts every Job reaches directly rather than through its proxy, such as an object store in the cluster")
	return c
}

// pools are the Runners beside the crawl's: a query's tests, requested runs, and authoring sessions,
// and where those sessions reach Copilot from.
type pools struct {
	tests, runs, authoring *execution.Runner
	egress                 authoringpool.Egress
}

// workerTokens lends each worker a read of its own repository through the App. Without an App there
// is nothing to lend: a person's token never leaves this process.
func workerTokens(app *ghapp.App) execution.RepositoryTokens {
	if app == nil {
		return nil
	}
	return app
}

// wireExecutor hands the crawl's analysis to Kubernetes Jobs when asked to, and answers the pools
// a query's own tests and requested runs use. Every Job runs under a grant this server signs, so
// there is no Kubernetes executor without a decision key.
func wireExecutor(ctx context.Context, c executorConfig, loop *supervisor.Supervisor, decisions *authz.Point,
	authzDir string, tokens execution.RepositoryTokens, stdout io.Writer) (pools, error) {
	switch c.mode {
	case "", "local":
		return pools{}, nil
	case "kubernetes":
	default:
		return pools{}, fmt.Errorf("serve: --executor is local or kubernetes, not %q", c.mode)
	}
	if decisions == nil {
		return pools{}, errors.New("serve: analysis Jobs run under grants this server signs; name its key with --authz-dir")
	}
	if c.image == "" {
		return pools{}, errors.New("serve: name the image analysis Jobs run with --worker-image")
	}
	k := cluster{c: c, decisions: decisions, stdout: stdout, costs: &execution.Costs{Log: stdout}}
	var err error
	if k.client, k.namespace, err = inCluster(c.namespace); err != nil {
		return pools{}, err
	}
	if err := publishTrust(ctx, k.client, k.namespace, c.trustConfigMap, authzDir); err != nil {
		return pools{}, err
	}
	if k.roots, err = workerRoots(c.spiffeRoots); err != nil {
		return pools{}, err
	}
	if k.objects, err = execution.S3FromEnv(ctx); err != nil {
		return pools{}, fmt.Errorf("serve: %w", err)
	}
	for _, name := range execution.S3Env {
		if v := os.Getenv(name); v != "" {
			k.env = append(k.env, corev1.EnvVar{Name: name, Value: v})
		}
	}

	analysis, err := k.newPool(ctx, c.analysis, nil)
	if err != nil {
		return pools{}, err
	}
	analysis.Tokens = tokens
	loop.Expander.Remote = analysis
	var out pools
	if out.tests, err = k.newPool(ctx, c.tests, nil); err != nil {
		return pools{}, err
	}
	if out.runs, err = k.newPool(ctx, c.runs, nil); err != nil {
		return pools{}, err
	}
	out.runs.Tokens = tokens
	if pack := runner.CustomPackRoot(); pack != "" {
		agent := &execution.Agent{Workspace: pack, Command: strings.Fields(c.agentCommand), Image: c.agentImage}
		if out.authoring, err = k.newPool(ctx, c.authoring, agent); err != nil {
			return pools{}, err
		}
		fmt.Fprintf(stdout, "serve: authoring sessions run as Jobs as %s, the Copilot CLI beside each\n",
			out.authoring.Identity)
		out.egress = k.listeners(ctx)
	}
	fmt.Fprintf(stdout, "serve: analysis runs as Jobs in %s, each as %s under a grant this server signs\n",
		k.namespace, analysis.Identity)
	fmt.Fprintf(stdout, "serve: a query's tests run as Jobs as %s, and requested runs as %s\n",
		out.tests.Identity, out.runs.Identity)
	return out, nil
}

// inCluster reaches the Kubernetes API this server runs under, and names the namespace its Jobs run
// in: the one asked for, or its own.
func inCluster(namespace string) (kubernetes.Interface, string, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, "", fmt.Errorf("serve: reaching the Kubernetes API: %w", err)
	}
	// Every attempt's Job is made and deleted through this one client, whose default of 5 requests a
	// second would hold back every pool; the API server's own fairness bounds what this costs it.
	cfg.QPS, cfg.Burst = 50, 100
	execution.MeasureKubernetesClient()
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, "", err
	}
	if namespace == "" {
		own, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
		if err != nil {
			return nil, "", fmt.Errorf("serve: name the namespace for analysis Jobs with --worker-namespace: %w", err)
		}
		namespace = strings.TrimSpace(string(own))
	}
	return client, namespace, nil
}

// workerRoots reads the CA certificates a worker's identity must chain to.
func workerRoots(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("serve: reading the roots a worker's identity chains to: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("serve: %s holds no certificate", path)
	}
	return roots, nil
}

// listeners are where the authoring pool's sessions reach Copilot from: the ready pods of the Service
// --authoring-worker-egress-proxy names, each pinned to by address, whose authorities verify as signed by
// the identity of --authoring-egress-service-account. Watched until ctx ends; without them, or where they
// cannot be watched, every session is refused, saying why, for as long as serve runs.
func (k cluster) listeners(ctx context.Context) authoringpool.Egress {
	service, err := listenerService(k.c.authoring.proxy)
	if err != nil {
		fmt.Fprintf(k.stdout, "serve: %v\n", err)
		return refusedEgress{err}
	}
	hosts := slices.Sorted(maps.Keys(egress.CopilotPaths))
	l := &agentnet.Listeners{Client: k.client, Namespace: k.namespace, Service: service,
		// Named as the chart names each listener's ports: the pool's, and its metrics beside it.
		Port: k.c.authoring.name, Publishing: k.c.authoring.name + "-m",
		Identity: fmt.Sprintf("spiffe://%s/ns/%s/sa/%s", k.c.trustDomain, k.namespace, k.c.egressServiceAccount),
		Roots:    k.roots, Hosts: hosts, Log: k.stdout}
	if err := l.Watch(ctx); err != nil {
		fmt.Fprintf(k.stdout, "serve: no session can begin: %v\n", err)
		return refusedEgress{l.Refusal()}
	}
	var reads []string
	for _, host := range hosts {
		reads = append(reads, fmt.Sprintf("%s, forwarding only GET and HEAD under %s", host,
			strings.Join(egress.CopilotPaths[host], " and ")))
	}
	fmt.Fprintf(k.stdout, "serve: sessions reach Copilot through one ready listener of %s each, pinned by address; "+
		"it reads %s with authorities only a session's agent trusts, once they verify as signed by %s\n",
		service, strings.Join(reads, ", and "), l.Identity)
	return l
}

// listenerService is the Service the authoring listeners' URL names, http://<service>:<port>, a Service
// in the workers' namespace.
func listenerService(proxy string) (string, error) {
	const named = "no session can reach Copilot: --authoring-worker-egress-proxy "
	if proxy == "" {
		return "", errors.New(named + "names no listener of the egress proxy for sessions to reach Copilot through")
	}
	u, err := url.Parse(proxy)
	if err != nil || u.Scheme != "http" || u.Port() == "" || !serviceName.MatchString(u.Hostname()) {
		return "", fmt.Errorf(named+"is %q, which is not http://<service>:<port>, a Service in the workers' namespace whose "+
			"ready pods each session is pinned to one of", proxy)
	}
	return u.Hostname(), nil
}

// serviceName is a Service's name, a DNS label: not an address, nor a name in another namespace.
var serviceName = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

// cluster is what every pool's Jobs share: where they run, the object store they reach as this server
// does, and the point that signs their grants.
type cluster struct {
	c         executorConfig
	client    kubernetes.Interface
	namespace string
	env       []corev1.EnvVar
	decisions *authz.Point
	objects   *execution.S3Store
	roots     *x509.CertPool
	stdout    io.Writer
	costs     *execution.Costs
}

// newPool is the Runner for one pool's Jobs, once the Jobs a previous server left running in it
// are stopped. A pool given an agent runs sessions, the Copilot CLI beside each worker on its budget.
func (k cluster) newPool(ctx context.Context, p poolFlags, agent *execution.Agent) (*execution.Runner, error) {
	budget, codeqlArgs, err := p.budget()
	if err != nil {
		return nil, fmt.Errorf("serve: %w", err)
	}
	placement, err := workerPlacement(k.c.placement)
	if err != nil {
		return nil, fmt.Errorf("serve: %w", err)
	}
	attestor, err := k.c.attestor()
	if err != nil {
		return nil, fmt.Errorf("serve: %w", err)
	}
	pull, err := k.c.pull()
	if err != nil {
		return nil, fmt.Errorf("serve: %w", err)
	}
	if agent != nil {
		agent.Resources = budget
		codeqlArgs = append(codeqlArgs, "--ql-mcp", k.c.qlmcp)
	}
	var credentials []corev1.EnvFromSource
	if p.s3Secret != "" {
		credentials = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: p.s3Secret}}}}
	}
	identity := fmt.Sprintf("spiffe://%s/ns/%s/sa/%s", k.c.trustDomain, k.namespace, p.serviceAccount)
	launcher := &execution.Kubernetes{Client: k.client, Namespace: k.namespace, Instance: k.c.instance, Image: k.c.image, PullPolicy: pull, Pool: p.name,
		ServiceAccount: p.serviceAccount, TrustConfigMap: k.c.trustConfigMap, Env: k.env, EnvFrom: credentials,
		Deadline: p.timeout, Args: codeqlArgs, Resources: budget, PriorityClass: k.c.priorityClass, Placement: placement, Agent: agent,
		Proxy: p.proxy, NoProxy: splitList(k.c.noProxy), Authority: k.c.authority, AttestorResources: attestor}
	reaped, err := launcher.Reap(ctx)
	if err != nil {
		return nil, fmt.Errorf("serve: %w", err)
	}
	if reaped > 0 {
		fmt.Fprintf(k.stdout, "serve: stopped %d %s jobs a previous server left running\n", reaped, p.name)
	}
	if err := launcher.Watch(ctx); err != nil {
		return nil, fmt.Errorf("serve: %w", err)
	}
	return &execution.Runner{Point: k.decisions, Objects: k.objects, Roots: k.roots, Pool: p.name, Identity: identity,
		Timeout: p.timeout, Launch: launcher, PackRoot: runner.CustomPackRoot, Packages: k.c.packages, Costs: k.costs}, nil
}

// imagePackages is the package cache of the image this server runs, which its workers run too, so it
// holds every pack a worker resolves; empty where no home is known. It is --worker-package-cache's
// default, so the home reaches a path only as a flag's value does.
func imagePackages() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codeql", "packages")
}

// remoteTests runs a query's tests in the test pool's Jobs, and everything else a tester does here.
type remoteTests struct {
	serve.QueryTester
	pool *execution.Runner
}

func (t remoteTests) RunTests(ctx context.Context, dirs []string) (runner.TestResult, error) {
	return t.pool.RunTests(ctx, runner.CustomPackRoot(), dirs)
}

// publishTrust puts the decision bundle where workers read it. Public keys only: the key stays here.
func publishTrust(ctx context.Context, client kubernetes.Interface, namespace, name, authzDir string) error {
	body, err := os.ReadFile(filepath.Join(authzDir, authz.BundleFile))
	if err != nil {
		return fmt.Errorf("serve: reading the decision bundle: %w", err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace,
		Labels: map[string]string{"app.kubernetes.io/name": "codeql-abom"}}, Data: map[string]string{authz.BundleFile: string(body)}}
	configMaps := client.CoreV1().ConfigMaps(namespace)
	_, err = configMaps.Create(ctx, cm, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = configMaps.Update(ctx, cm, metav1.UpdateOptions{})
	}
	if err != nil {
		return fmt.Errorf("serve: publishing the decision bundle: %w", err)
	}
	return nil
}

// pull is when nodes pull the worker image, refusing a policy Kubernetes would not read.
func (c executorConfig) pull() (corev1.PullPolicy, error) {
	switch p := corev1.PullPolicy(c.pullPolicy); p {
	case "", corev1.PullAlways, corev1.PullIfNotPresent, corev1.PullNever:
		return p, nil
	}
	return "", fmt.Errorf("--worker-image-pull-policy %q is Always, IfNotPresent or Never", c.pullPolicy)
}

// attestor is what the attestor beside every Job's worker is given, as the flags size it.
func (c executorConfig) attestor() (corev1.ResourceRequirements, error) {
	out := corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}
	for _, q := range []struct {
		flag, value string
		into        corev1.ResourceList
		name        corev1.ResourceName
	}{
		{"attestor-cpu", c.attestorCPU, out.Requests, corev1.ResourceCPU},
		{"attestor-memory", c.attestorMemory, out.Requests, corev1.ResourceMemory},
		{"attestor-memory-limit", c.attestorMemoryLimit, out.Limits, corev1.ResourceMemory},
	} {
		quantity, err := resource.ParseQuantity(q.value)
		if err != nil || quantity.Sign() <= 0 {
			return corev1.ResourceRequirements{}, fmt.Errorf("--%s %q is not a positive quantity", q.flag, q.value)
		}
		q.into[q.name] = quantity
	}
	return out, nil
}

// workerPlacement reads --worker-placement, refusing anything it does not name: a key mistyped and
// dropped places every Job wherever there is room, or nowhere at all on a tainted node group.
func workerPlacement(flag string) (execution.Placement, error) {
	var p execution.Placement
	if strings.TrimSpace(flag) == "" {
		return p, nil
	}
	dec := json.NewDecoder(strings.NewReader(flag))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("--worker-placement: %w", err)
	}
	if dec.More() {
		return p, errors.New("--worker-placement: holds more than one placement")
	}
	return p, nil
}

// CodeQL is told 3/5 of a Job's memory, leaving room beside its two JVMs for git and the worker, since
// it would otherwise size its heap from the node; told less than minCodeQLRAM MiB it refuses every
// analysis ("Evaluator heap must be at least 384.00 MiB"), so a Job is given at least 1792Mi.
const minCodeQLRAM = 1075

// codeqlRAM is the RAM in MiB CodeQL is told inside a Job given memory, refusing too little.
func codeqlRAM(memory resource.Quantity) (int64, error) {
	ram := memory.Value() / (1 << 20) * 3 / 5
	if err := enoughForCodeQL(ram); err != nil {
		return 0, fmt.Errorf("%s: %w; give each Job at least 1792Mi", memory.String(), err)
	}
	return ram, nil
}

// enoughForCodeQL refuses a RAM budget in MiB that CodeQL cannot evaluate in; zero lets it decide.
func enoughForCodeQL(ram int64) error {
	if ram != 0 && ram < minCodeQLRAM {
		return fmt.Errorf("CodeQL is told %d MiB, less than the %d it needs", ram, minCodeQLRAM)
	}
	return nil
}

// budget is what each of the pool's Jobs is given, and the CodeQL budget that fits inside it. The CPU
// limit keeps analysis off the coordinator's and the database's cores.
func (p poolFlags) budget() (corev1.ResourceRequirements, []string, error) {
	refused := func(flag string, err error) (corev1.ResourceRequirements, []string, error) {
		return corev1.ResourceRequirements{}, nil, fmt.Errorf("--%s%s: %w", p.prefix, flag, err)
	}
	if p.timeout <= 0 {
		return corev1.ResourceRequirements{}, nil, fmt.Errorf("--%stimeout must be positive, not %s", p.prefix, p.timeout)
	}
	request, err := resource.ParseQuantity(p.cpu)
	if err != nil {
		return refused("cpu", err)
	}
	limit := request
	if p.cpuLimit != "" {
		if limit, err = resource.ParseQuantity(p.cpuLimit); err != nil {
			return refused("cpu-limit", err)
		}
	}
	mem, err := resource.ParseQuantity(p.memory)
	if err != nil {
		return refused("memory", err)
	}
	ram, err := codeqlRAM(mem)
	if err != nil {
		return refused("memory", err)
	}
	out := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: request, corev1.ResourceMemory: mem},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: mem}}
	threads := request.Value()
	if !limit.IsZero() {
		out.Limits[corev1.ResourceCPU] = limit
		threads = limit.Value()
	}
	return out, []string{"--threads", fmt.Sprint(max(1, threads)), "--ram", fmt.Sprint(ram)}, nil
}
