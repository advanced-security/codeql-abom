package execution

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/egress"
	"github.com/advanced-security/codeql-abom/internal/harness"
)

// An attempt is one Job running the pool's ServiceAccount with its SPIFFE identity, holding no API
// token, and its grant and lent token in a Secret the Job owns. It runs at the pool's priority, below
// the coordinator and the database it must never displace.
func TestAnAttemptIsAJobOfThePoolsIdentityThatOwnsItsSecret(t *testing.T) {
	client := fake.NewSimpleClientset()
	k := &Kubernetes{Client: client, Namespace: "abom", Image: "abom:dev", Pool: "discovery",
		ServiceAccount: "abom-worker-discovery", TrustConfigMap: "abom-decision-trust", Deadline: time.Hour,
		PriorityClass: "abom-worker"}
	ctx := context.Background()
	attempt := "0123456789abcdef01234567"
	if err := k.Start(ctx, Launch{Attempt: attempt, Grant: authz.Envelope{PayloadType: authz.PayloadType},
		Secrets: map[string]string{"GITHUB_TOKEN": "t0k"}}); err != nil {
		t.Fatal(err)
	}

	name := k.name(attempt)
	job, err := client.BatchV1().Jobs("abom").Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if pod.PriorityClassName != "abom-worker" {
		t.Errorf("pod runs at priority class %q; want the pool's", pod.PriorityClassName)
	}
	if pod.ServiceAccountName != "abom-worker-discovery" || pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Errorf("pod runs %q with token automount %v", pod.ServiceAccountName, pod.AutomountServiceAccountToken)
	}
	// What a namespace's Services are named and where they listen is no worker's business.
	if pod.EnableServiceLinks == nil || *pod.EnableServiceLinks {
		t.Error("the pod is told every Service in its namespace in its environment")
	}
	csi := slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool {
		return v.CSI != nil && v.CSI.Driver == "spiffe.csi.cert-manager.io"
	})
	if !csi || *pod.SecurityContext.RunAsNonRoot != true {
		t.Errorf("the pod has no SPIFFE volume (%v) or runs as root", csi)
	}
	secret, err := client.CoreV1().Secrets("abom").Get(ctx, name, metav1.GetOptions{})
	if err != nil || len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0].Kind != "Job" || string(secret.Data["GITHUB_TOKEN"]) != "t0k" {
		t.Errorf("secret = %+v, %v", secret, err)
	}
	for _, e := range pod.Containers[0].Env {
		if e.Name == "GITHUB_TOKEN" && e.Value != "" {
			t.Error("the token is in the Job spec rather than referenced from its Secret")
		}
	}
}

// container is the one of pod named name, among its containers and its sidecars.
func container(t *testing.T, pod corev1.PodSpec, name string) corev1.Container {
	t.Helper()
	for _, c := range append(slices.Clone(pod.InitContainers), pod.Containers...) {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("the pod runs no %s container", name)
	return corev1.Container{}
}

// A worker reads a repository, or what an agent left, and the CLI follows a link in what it reads, so
// every pool's worker holds none of the attempt's secrets: an attestor beside it holds the grant, the
// decision bundle, the SPIFFE identity, the attempt's key and the object store, and the two share only
// a socket's directory. The attestor is a sidecar, so it outlives the worker's grace period.
func TestAnAttestorBesideEveryWorkerHoldsItsSecrets(t *testing.T) {
	client := fake.NewSimpleClientset()
	k := &Kubernetes{Client: client, Namespace: "abom", Image: "abom:dev", Pool: "discovery",
		ServiceAccount: "abom-worker-discovery", TrustConfigMap: "abom-decision-trust", Deadline: time.Hour,
		Env:     []corev1.EnvVar{{Name: "ABOM_S3_BUCKET", Value: "abom"}},
		EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "abom-s3"}}}}}
	ctx := context.Background()
	attempt := "0123456789abcdef01234567"
	if err := k.Start(ctx, Launch{Attempt: attempt, Grant: authz.Envelope{PayloadType: authz.PayloadType},
		Secrets: map[string]string{AttemptKeySecret: "-----BEGIN PRIVATE KEY-----", TokenSecret: "t0k"}}); err != nil {
		t.Fatal(err)
	}
	job, err := client.BatchV1().Jobs("abom").Get(ctx, k.name(attempt), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	attestor, worker := container(t, pod, "attestor"), container(t, pod, "worker")
	if attestor.RestartPolicy == nil || *attestor.RestartPolicy != corev1.ContainerRestartPolicyAlways || pod.InitContainers[0].Name != "attestor" {
		t.Error("the attestor is not a sidecar started before the worker")
	}
	theAttestorAloneMountsTheAttempt(t, attestor, worker)
	theAttestorAloneHoldsTheAttempt(t, attestor, worker)
	if job.Spec.Template.Annotations["eks.amazonaws.com/skip-containers"] != "worker,agent" {
		t.Errorf("a cloud role annotated on the pool's ServiceAccount would reach the worker: %v", job.Spec.Template.Annotations)
	}
	// An attempt that is evicted fails and is never retried, so a node scaled in under it loses its work.
	if job.Spec.Template.Annotations["cluster-autoscaler.kubernetes.io/safe-to-evict"] != "false" ||
		job.Spec.Template.Annotations["karpenter.sh/do-not-disrupt"] != "true" {
		t.Errorf("an autoscaler may take an attempt's node from under it: %v", job.Spec.Template.Annotations)
	}
	if attestor.SecurityContext == nil || attestor.SecurityContext.ReadOnlyRootFilesystem == nil ||
		!*attestor.SecurityContext.ReadOnlyRootFilesystem {
		t.Error("the attestor may write its root filesystem")
	}
}

// theAttestorAloneMountsTheAttempt checks that only the attestor mounts the grant, trust and identity,
// and that the two share the socket's directory and nothing else.
func theAttestorAloneMountsTheAttempt(t *testing.T, attestor, worker corev1.Container) {
	t.Helper()
	mounts := func(c corev1.Container) map[string]string {
		out := map[string]string{}
		for _, m := range c.VolumeMounts {
			out[m.Name] = m.MountPath
		}
		return out
	}
	am, wm := mounts(attestor), mounts(worker)
	for _, v := range []string{"grant", "trust", "spiffe"} {
		if am[v] == "" || wm[v] != "" {
			t.Errorf("%s is mounted by the attestor at %q and by the worker at %q", v, am[v], wm[v])
		}
	}
	if am["attest"] == "" || am["attest"] != wm["attest"] || am["scratch"] != "" {
		t.Errorf("the attestor and worker share %q and %q, and the attestor reads the scratch at %q",
			am["attest"], wm["attest"], am["scratch"])
	}
}

// theAttestorAloneHoldsTheAttempt checks that the attempt's key and object store are in the attestor's
// environment and the worker holds only the token it reads with.
func theAttestorAloneHoldsTheAttempt(t *testing.T, attestor, worker corev1.Container) {
	t.Helper()
	env := func(c corev1.Container) map[string]bool {
		out := map[string]bool{}
		for _, e := range c.Env {
			out[e.Name] = true
		}
		return out
	}
	ae, we := env(attestor), env(worker)
	if !ae[AttemptKeySecret] || !ae["ABOM_S3_BUCKET"] || len(attestor.EnvFrom) != 1 {
		t.Errorf("the attestor holds %v and %d sources; want the attempt's key and the object store", ae, len(attestor.EnvFrom))
	}
	if we[AttemptKeySecret] || we["ABOM_S3_BUCKET"] || len(worker.EnvFrom) != 0 || !we[TokenSecret] || ae[TokenSecret] {
		t.Errorf("the worker holds %v and %d sources; want the token it reads with and nothing of the attempt's", we, len(worker.EnvFrom))
	}
}

// Every pool reaches out through its own listener of the egress proxy, which admits only the hosts that
// pool needs: its worker and its attestor are told to, in both spellings tools read, and reach directly
// only the pod's loopback and what the cluster serves inside it.
func TestEveryWorkerReachesOutThroughItsPoolsProxy(t *testing.T) {
	k := &Kubernetes{Client: fake.NewSimpleClientset(), Namespace: "abom", Image: "abom:dev", Pool: "discovery",
		Deadline: time.Hour, Proxy: "http://abom-egress-proxy:3129", NoProxy: []string{"minio.abom.svc"}}
	pod := k.job("abom-discovery-0123", map[string]string{}, Launch{}, nil).Spec.Template.Spec
	for _, name := range []string{"worker", "attestor"} {
		env := map[string]string{}
		for _, e := range container(t, pod, name).Env {
			env[e.Name] = e.Value
		}
		for _, v := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
			if env[v] != k.Proxy {
				t.Errorf("the %s's %s is %q; want its pool's proxy", name, v, env[v])
			}
		}
		for _, v := range []string{"NO_PROXY", "no_proxy"} {
			if env[v] != "127.0.0.1,localhost,minio.abom.svc" {
				t.Errorf("the %s's %s is %q", name, v, env[v])
			}
		}
	}
	k.Proxy, k.NoProxy = "", nil
	pod = k.job("abom-discovery-0123", map[string]string{}, Launch{}, nil).Spec.Template.Spec
	for _, e := range container(t, pod, "worker").Env {
		if strings.Contains(strings.ToUpper(e.Name), "PROXY") {
			t.Errorf("a pool given no proxy names %s=%q", e.Name, e.Value)
		}
	}
}

// A cluster keeps analysis on nodes set aside for it, tainted so nothing else lands there: an attempt
// that neither selects nor tolerates them waits forever, and one placed anywhere competes with the
// coordinator and the database for their nodes.
func TestEveryAttemptIsPlacedWhereThePoolsAreSetAside(t *testing.T) {
	placement := Placement{NodeSelector: map[string]string{"abom.github.com/nodes": "analysis"},
		Tolerations: []corev1.Toleration{{Key: "abom.github.com/analysis", Operator: corev1.TolerationOpExists,
			Effect: corev1.TaintEffectNoSchedule}}}
	k := &Kubernetes{Client: fake.NewSimpleClientset(), Namespace: "abom", Image: "abom:dev", Pool: "discovery",
		Deadline: time.Hour, Placement: placement}
	for _, agent := range []*Agent{nil, {Workspace: "/var/lib/abom/custom-queries", Command: []string{"copilot"}}} {
		k.Agent = agent
		pod := k.job("abom-discovery-0123", map[string]string{}, Launch{}, nil).Spec.Template.Spec
		if !reflect.DeepEqual(pod.NodeSelector, placement.NodeSelector) || !reflect.DeepEqual(pod.Tolerations, placement.Tolerations) {
			t.Errorf("a pod with agent %v selects %v and tolerates %v; want the placement %+v",
				agent != nil, pod.NodeSelector, pod.Tolerations, placement)
		}
	}
}

// An attempt's worker and attestor, and a session's agent, are pulled as the coordinator's image is: a
// tag pushed again would otherwise run new code in the coordinator and a node's cached old code in its
// Jobs.
func TestAnAttemptsContainersArePulledAsThePoolSays(t *testing.T) {
	for _, policy := range []corev1.PullPolicy{"", corev1.PullAlways, corev1.PullIfNotPresent, corev1.PullNever} {
		for _, agent := range []*Agent{nil, {Workspace: "/var/lib/abom/custom-queries", Image: "abom:1.0.0-authoring"}} {
			k := &Kubernetes{Client: fake.NewSimpleClientset(), Namespace: "abom", Image: "abom:1.0.0", Pool: "discovery",
				Deadline: time.Hour, PullPolicy: policy, Agent: agent}
			pod := k.job("abom-discovery-0123", map[string]string{}, Launch{}, nil).Spec.Template.Spec
			containers := append(pod.InitContainers, pod.Containers...)
			if agent != nil && !slices.ContainsFunc(containers, func(c corev1.Container) bool { return c.Name == "agent" }) {
				t.Fatal("a session's pod runs no agent")
			}
			for _, c := range containers {
				if c.ImagePullPolicy != policy {
					t.Errorf("with %q the %s container is pulled %q", policy, c.Name, c.ImagePullPolicy)
				}
			}
		}
	}
}

// A worker writes only where a volume is mounted: its scratch directory, and /tmp, where CodeQL's JVM
// keeps its own files. Everything else, HOME and the packs the image installed beneath it included,
// is read-only as the coordinator's is, so no attempt changes what the next one in its pod runs.
func TestAWorkerWritesOnlyToItsVolumes(t *testing.T) {
	k := &Kubernetes{Client: fake.NewSimpleClientset(), Namespace: "abom", Image: "abom:dev", Pool: "discovery",
		Deadline: time.Hour}
	pod := k.job("abom-discovery-0123", map[string]string{}, Launch{}, nil).Spec.Template.Spec
	c := pod.Containers[0]
	if c.SecurityContext.ReadOnlyRootFilesystem == nil || !*c.SecurityContext.ReadOnlyRootFilesystem {
		t.Error("a worker's root filesystem is writable")
	}
	volumes := map[string]corev1.Volume{}
	for _, v := range pod.Volumes {
		volumes[v.Name] = v
	}
	writable := map[string]bool{}
	for _, m := range c.VolumeMounts {
		if v, ok := volumes[m.Name]; ok && v.EmptyDir != nil && !m.ReadOnly {
			writable[m.MountPath] = true
		}
	}
	for _, path := range []string{podWork, "/tmp"} {
		if !writable[path] {
			t.Errorf("%s is not a writable volume of the attempt's own", path)
		}
	}
	if !slices.Contains(c.Args, podWork) {
		t.Errorf("the worker is not told to work in %s: %v", podWork, c.Args)
	}
	// The lock every CodeQL invocation takes is made in the user's cache directory, which would
	// otherwise be beneath the read-only HOME; every analysis failed on kind before it began.
	var cache string
	for _, e := range c.Env {
		if e.Name == "XDG_CACHE_HOME" {
			cache = e.Value
		}
	}
	if !slices.ContainsFunc(slices.Collect(maps.Keys(writable)), func(m string) bool {
		return cache != "" && (cache == m || strings.HasPrefix(cache, m+"/"))
	}) {
		t.Errorf("the worker's cache directory %q is not on a writable volume", cache)
	}
}

// Two releases can share a namespace, and a coordinator starting reaps its own release's leftover
// Jobs, never the other's, whose coordinator is still collecting them.
func TestACoordinatorReapsOnlyItsOwnReleasesJobs(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx := context.Background()
	ours := &Kubernetes{Client: client, Namespace: "shared", Pool: "discovery", Instance: "abom"}
	theirs := &Kubernetes{Client: client, Namespace: "shared", Pool: "discovery", Instance: "abom-staging"}
	for _, l := range []struct {
		k       *Kubernetes
		attempt string
	}{{ours, "aaaaaaaaaaaaaaaa01"}, {theirs, "bbbbbbbbbbbbbbbb02"}} {
		if err := l.k.Start(ctx, Launch{Attempt: l.attempt, Grant: authz.Envelope{PayloadType: authz.PayloadType}}); err != nil {
			t.Fatal(err)
		}
	}

	if reaped, err := ours.Reap(ctx); err != nil || reaped != 1 {
		t.Fatalf("reaped %d, %v; want this release's one Job", reaped, err)
	}
	jobs, err := client.BatchV1().Jobs("shared").List(ctx, metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 1 || jobs.Items[0].Labels["app.kubernetes.io/instance"] != "abom-staging" {
		t.Errorf("left %+v, %v; want the other release's Job alone", jobs.Items, err)
	}
}

// A coordinator that stopped leaves its Jobs running with nobody to collect their results, and the
// next one releases their claims; it reaps its own pool's Jobs and nobody else's.
func TestAStartingCoordinatorReapsOnlyItsPoolsLeftoverJobs(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx := context.Background()
	discovery := &Kubernetes{Client: client, Namespace: "abom", Pool: "discovery"}
	qlaas := &Kubernetes{Client: client, Namespace: "abom", Pool: "qlaas-test"}
	for _, l := range []struct {
		k       *Kubernetes
		attempt string
	}{{discovery, "aaaaaaaaaaaaaaaa01"}, {discovery, "bbbbbbbbbbbbbbbb02"}, {qlaas, "cccccccccccccccc03"}} {
		if err := l.k.Start(ctx, Launch{Attempt: l.attempt, Grant: authz.Envelope{PayloadType: authz.PayloadType}}); err != nil {
			t.Fatal(err)
		}
	}
	unrelated := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "nightly-backup", Namespace: "abom"}}
	if _, err := client.BatchV1().Jobs("abom").Create(ctx, unrelated, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	reaped, err := discovery.Reap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reaped != 2 {
		t.Errorf("reaped %d jobs; want the discovery pool's 2", reaped)
	}
	jobs, err := client.BatchV1().Jobs("abom").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, j := range jobs.Items {
		left = append(left, j.Name)
	}
	slices.Sort(left)
	if want := []string{"abom-qlaas-test-cccccccccccccccc", "nightly-backup"}; !slices.Equal(left, want) {
		t.Errorf("left %v; want %v", left, want)
	}
	// A leftover Job's Secret holds a token as live as a running one's, so it goes by name with the
	// Job rather than waiting on garbage collection.
	secrets, err := client.CoreV1().Secrets("abom").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, s := range secrets.Items {
		kept = append(kept, s.Name)
	}
	if want := []string{"abom-qlaas-test-cccccccccccccccc"}; !slices.Equal(kept, want) {
		t.Errorf("left Secrets %v; want only the other pool's %v", kept, want)
	}
}

// The Secret holding a grant and a lent token is owned by its Job from the moment it exists, so
// nothing a coordinator does or fails to do after creating it can leave it behind: the Job is made
// suspended, the Secret is made owned by it, and only then does the Job start.
func TestAnAttemptsSecretIsOwnedByItsJobFromTheMomentItExists(t *testing.T) {
	client := fake.NewSimpleClientset()
	k := &Kubernetes{Client: client, Namespace: "abom", Image: "abom:dev", Pool: "discovery", Deadline: time.Hour}
	ctx := context.Background()
	if err := k.Start(ctx, Launch{Attempt: "0123456789abcdef01", Grant: authz.Envelope{PayloadType: authz.PayloadType},
		Secrets: map[string]string{"GITHUB_TOKEN": "t0k"}}); err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, a := range client.Actions() {
		steps = append(steps, a.GetVerb()+" "+a.GetResource().Resource)
		switch create, ok := a.(k8stesting.CreateAction); {
		case ok && a.GetVerb() == "create":
			switch obj := create.GetObject().(type) {
			case *batchv1.Job:
				if obj.Spec.Suspend == nil || !*obj.Spec.Suspend {
					t.Error("the Job was created running, before its Secret existed")
				}
			case *corev1.Secret:
				if len(obj.OwnerReferences) != 1 || obj.OwnerReferences[0].Kind != "Job" {
					t.Errorf("the Secret was created owned by %+v; want its Job", obj.OwnerReferences)
				}
			}
		case a.GetVerb() == "update" && a.GetResource().Resource == "secrets":
			t.Error("the Secret was updated after it was made, so for a moment nothing owned it")
		}
	}
	if want := []string{"create jobs", "create secrets", "patch jobs"}; !slices.Equal(steps, want) {
		t.Errorf("starting an attempt did %v; want %v", steps, want)
	}
	job, err := client.BatchV1().Jobs("abom").Get(ctx, k.name("0123456789abcdef01"), metav1.GetOptions{})
	if err != nil || (job.Spec.Suspend != nil && *job.Spec.Suspend) {
		t.Errorf("after starting, the Job is %+v, %v; want it resumed", job.Spec.Suspend, err)
	}
}

// A Secret that cannot be made leaves no Job waiting for it.
func TestAnAttemptWhoseSecretCannotBeMadeLeavesNoJob(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("quota exceeded")
	})
	k := &Kubernetes{Client: client, Namespace: "abom", Pool: "discovery", Deadline: time.Hour}
	ctx := context.Background()
	if err := k.Start(ctx, Launch{Attempt: "0123456789abcdef01", Grant: authz.Envelope{PayloadType: authz.PayloadType}}); err == nil {
		t.Fatal("an attempt without its Secret started")
	}
	if jobs, _ := client.BatchV1().Jobs("abom").List(ctx, metav1.ListOptions{}); len(jobs.Items) != 0 {
		t.Errorf("%d Jobs were left waiting for a Secret that was never made", len(jobs.Items))
	}
}

// pinned is a listener a test's session is pinned to: one address, and the certificates of a real
// pair of authorities.
func pinned(t *testing.T) Egress {
	t.Helper()
	a, err := egress.NewAuthorities([]string{"api.github.com"}, egress.RotationPeriod, nil)
	if err != nil {
		t.Fatal(err)
	}
	current, next, _, err := a.Pair()
	if err != nil {
		t.Fatal(err)
	}
	return Egress{Proxy: "http://10.244.1.7:3128", Authorities: append(current, next...)}
}

// sessionLauncher is the authoring pool's launcher on client: an object store inside the cluster and a
// credential agent at an address are reached directly, and the store resolves where resolve says.
func sessionLauncher(client kubernetes.Interface, resolve func(context.Context, string) ([]string, error)) *Kubernetes {
	return &Kubernetes{Client: client, Namespace: "abom", Image: "abom:dev", Pool: "authoring",
		ServiceAccount: "abom-worker-authoring", TrustConfigMap: "abom-decision-trust", Deadline: time.Hour,
		Env: []corev1.EnvVar{{Name: "ABOM_S3_BUCKET", Value: "abom"}},
		EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "abom-s3"}}}},
		Proxy: "http://abom-egress-proxy:3128", NoProxy: []string{"s3.abom-deps", "169.254.170.23", ".svc"}, Resolve: resolve,
		Agent: &Agent{Workspace: "/var/lib/abom/custom-queries", Command: []string{"copilot"}}}
}

// inCluster resolves the object store as the coordinator's DNS would, and nothing else.
func inCluster(_ context.Context, host string) ([]string, error) {
	if host == "s3.abom-deps" {
		return []string{"10.96.0.20"}, nil
	}
	return nil, fmt.Errorf("no such host %s", host)
}

// launchedSession is what an authoring session's launch made, sealed or not, pinned to egress: its
// pod's spec, its Secret, and the client it was made through.
func launchedSession(t *testing.T, sealed bool, pin Egress) (corev1.PodSpec, *corev1.Secret, *fake.Clientset) {
	t.Helper()
	client := fake.NewSimpleClientset()
	k := sessionLauncher(client, inCluster)
	ctx := context.Background()
	attempt := "0123456789abcdef01234567"
	if err := k.Start(ctx, Launch{Attempt: attempt, Grant: authz.Envelope{PayloadType: authz.PayloadType},
		Secrets: map[string]string{CopilotTokenSecret: "ghs_x", AgentConnectionSecret: "c0nn",
			AttemptKeySecret: "-----BEGIN PRIVATE KEY-----\nattempt\n-----END PRIVATE KEY-----\n"},
		Sealed: sealed, Egress: pin}); err != nil {
		t.Fatal(err)
	}
	job, err := client.BatchV1().Jobs("abom").Get(ctx, k.name(attempt), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := client.CoreV1().Secrets("abom").Get(ctx, k.name(attempt), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if len(pod.InitContainers) != 2 || len(pod.Containers) != 1 {
		t.Fatalf("the pod runs %d init containers and %d containers", len(pod.InitContainers), len(pod.Containers))
	}
	return pod, secret, client
}

// sessionPod is the pod an authoring session's Job runs, sealed or not: its spec, the agent, and the
// worker.
func sessionPod(t *testing.T, sealed bool) (corev1.PodSpec, corev1.Container, corev1.Container) {
	t.Helper()
	pod, _, _ := launchedSession(t, sealed, pinned(t))
	return pod, container(t, pod, "agent"), container(t, pod, "worker")
}

// envOf is a container's variables by name, as values: one read from a Secret is empty.
func envOf(c corev1.Container) map[string]string {
	out := map[string]string{}
	for _, e := range c.Env {
		out[e.Name] = e.Value
	}
	return out
}

// A session's pod reaches out only through the one listener it was pinned to, by address, since it has
// no DNS to find a Service by: its worker and attestor reach directly only the pod's loopback and what
// the cluster serves inside it, and its agent only its loopback, told to use the proxy as Node is only
// when asked.
func TestASessionsPodReachesOutOnlyThroughTheListenerItIsPinnedTo(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		pod, _, _ := launchedSession(t, sealed, pinned(t))
		for name, direct := range map[string]string{"worker": "127.0.0.1,localhost,s3.abom-deps,169.254.170.23,.svc",
			"attestor": "127.0.0.1,localhost,s3.abom-deps,169.254.170.23,.svc", "agent": "127.0.0.1,localhost"} {
			env := envOf(container(t, pod, name))
			for _, v := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
				if env[v] != "http://10.244.1.7:3128" {
					t.Errorf("sealed %v: the %s's %s is %q; want the listener it is pinned to", sealed, name, v, env[v])
				}
			}
			if env["NO_PROXY"] != direct || env["no_proxy"] != direct {
				t.Errorf("sealed %v: the %s reaches %q directly; want %q", sealed, name, env["NO_PROXY"], direct)
			}
		}
		if env := envOf(container(t, pod, "agent")); env["NODE_USE_ENV_PROXY"] != "1" {
			t.Errorf("sealed %v: the agent's Node is not told to use the proxy", sealed)
		}
	}
}

// A session's pod has no DNS, so a lookup fails at once rather than being a way out the proxy never
// sees. What it reaches directly, such as an object store inside the cluster, the coordinator resolves
// as it launches the pod, which finds it in its hosts file; an address is reached as it is, and a
// suffix resolves to nothing. Every other pool's pods keep the cluster's DNS.
func TestASessionsPodHasNoDNSAndFindsWhatItReachesDirectlyInItsHostsFile(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		pod, _, _ := launchedSession(t, sealed, pinned(t))
		if pod.DNSPolicy != corev1.DNSNone || pod.DNSConfig == nil ||
			!slices.Equal(pod.DNSConfig.Nameservers, []string{"127.0.0.1"}) || len(pod.DNSConfig.Searches) != 0 {
			t.Errorf("sealed %v: the pod's DNS is %q, %+v; want none it could reach", sealed, pod.DNSPolicy, pod.DNSConfig)
		}
		want := []corev1.HostAlias{{IP: "10.96.0.20", Hostnames: []string{"s3.abom-deps"}}}
		if !reflect.DeepEqual(pod.HostAliases, want) {
			t.Errorf("sealed %v: the pod's hosts file holds %+v; want %+v", sealed, pod.HostAliases, want)
		}
	}
	k := &Kubernetes{Client: fake.NewSimpleClientset(), Namespace: "abom", Image: "abom:dev", Pool: "discovery",
		Deadline: time.Hour, Proxy: "http://abom-egress-proxy:3129", NoProxy: []string{"s3.abom-deps"}}
	pod := k.job("abom-discovery-0123", map[string]string{}, Launch{}, nil).Spec.Template.Spec
	if pod.DNSPolicy == corev1.DNSNone || pod.DNSConfig != nil || pod.HostAliases != nil {
		t.Errorf("an analysis pod's DNS is %q, %+v, %+v; want the cluster's", pod.DNSPolicy, pod.DNSConfig, pod.HostAliases)
	}
}

// A store of its own is addressed by the SDK at the bucket's name ahead of the endpoint's host, unless it
// is asked for path-style, the endpoint is an address, or the bucket's name is no host label: over http
// a dotted name is one label to a part, and over https it is no label at all.
func TestS3VirtualHostIsTheBucketAheadOfTheEndpointsHostWhereTheSDKAddressesItSo(t *testing.T) {
	for name, c := range map[string]struct {
		endpoint, bucket string
		pathStyle        bool
		virtual, host    string
	}{
		"a service":                              {"https://s3.store.svc", "abom", false, "abom.s3.store.svc", "s3.store.svc"},
		"a service with a port":                  {"http://s3.abom-deps:9000", "abom", false, "abom.s3.abom-deps", "s3.abom-deps"},
		"path-style":                             {"http://s3.abom-deps:9000", "abom", true, "", ""},
		"no endpoint of its own":                 {"", "abom", false, "", ""},
		"an address":                             {"http://10.96.0.20:9000", "abom", false, "", ""},
		"a dotted bucket over http":              {"http://s3.abom-deps:9000", "logs.archive", false, "logs.archive.s3.abom-deps", "s3.abom-deps"},
		"a dotted bucket over https":             {"https://s3.store.svc", "logs.archive", false, "", ""},
		"a dotted bucket with a label too short": {"http://s3.abom-deps:9000", "my.bucket", false, "", ""},
		"a bucket named as an address":           {"http://s3.abom-deps:9000", "192.168.100.1", false, "", ""},
		"a bucket in capitals":                   {"http://s3.abom-deps:9000", "Abom", false, "", ""},
		"a bucket too short":                     {"http://s3.abom-deps:9000", "ab", false, "", ""},
	} {
		if virtual, host := S3VirtualHost(c.endpoint, c.bucket, c.pathStyle); virtual != c.virtual || host != c.host {
			t.Errorf("%s: addressed at %q from %q; want %q from %q", name, virtual, host, c.virtual, c.host)
		}
	}
}

// With path-style off, a session's pod addresses its object store at the bucket's own name under the
// endpoint, which is no name the coordinator's DNS knows. The pod has no DNS, so its hosts file answers
// that name at the addresses of the endpoint's host, and never asks for the one it could not look up. The
// endpoint is named to be reached directly as a host or as host:port, and either way it is found.
func TestASessionsPodFindsAVirtualHostedObjectStoreAtItsEndpointsAddresses(t *testing.T) {
	for _, direct := range []string{"s3.abom-deps", "s3.abom-deps:9000"} {
		var asked []string
		resolve := func(ctx context.Context, host string) ([]string, error) {
			asked = append(asked, host)
			return inCluster(ctx, host)
		}
		k := sessionLauncher(fake.NewSimpleClientset(), resolve)
		k.NoProxy = []string{direct}
		k.Env = []corev1.EnvVar{{Name: "ABOM_S3_BUCKET", Value: "abom"}, {Name: "ABOM_S3_ENDPOINT", Value: "http://s3.abom-deps:9000"},
			{Name: "ABOM_S3_PATH_STYLE", Value: "false"}}
		aliases, err := k.hostAliases(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		want := []corev1.HostAlias{{IP: "10.96.0.20", Hostnames: []string{"abom.s3.abom-deps", "s3.abom-deps"}}}
		if !reflect.DeepEqual(aliases, want) {
			t.Errorf("direct %q: the pod's hosts file holds %+v; want %+v", direct, aliases, want)
		}
		if slices.Contains(asked, "abom.s3.abom-deps") {
			t.Errorf("direct %q: the coordinator looked up %v, which its DNS does not know", direct, asked)
		}
		k.Env[2].Value = "true"
		aliases, err = k.hostAliases(context.Background())
		if want := []corev1.HostAlias{{IP: "10.96.0.20", Hostnames: []string{"s3.abom-deps"}}}; err != nil || !reflect.DeepEqual(aliases, want) {
			t.Errorf("direct %q: with path-style the pod's hosts file holds %+v, %v; want %+v", direct, aliases, err, want)
		}
	}
}

// A session is launched only pinned to a listener, and once each host its pod reaches directly is
// resolved: a pod launched otherwise could reach nothing, and would fail with nobody told why.
func TestASessionIsLaunchedOnlyPinnedAndWithWhatItReachesDirectlyResolved(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx := context.Background()
	launch := Launch{Attempt: "0123456789abcdef01234567", Grant: authz.Envelope{PayloadType: authz.PayloadType},
		Secrets: map[string]string{CopilotTokenSecret: "ghs_x", AgentConnectionSecret: "c0nn"}}
	if err := sessionLauncher(client, inCluster).Start(ctx, launch); err == nil || !strings.Contains(err.Error(), "pinned") {
		t.Errorf("a session pinned to no listener answered %v", err)
	}
	launch.Egress = pinned(t)
	refusing := func(context.Context, string) ([]string, error) { return nil, errors.New("no such host") }
	if err := sessionLauncher(client, refusing).Start(ctx, launch); err == nil || !strings.Contains(err.Error(), "s3.abom-deps") {
		t.Errorf("a session whose object store resolves to nothing answered %v", err)
	}
	if jobs, _ := client.BatchV1().Jobs("abom").List(ctx, metav1.ListOptions{}); len(jobs.Items) != 0 {
		t.Errorf("%d Jobs were made for sessions that could reach nothing", len(jobs.Items))
	}
}

// Only the agent trusts the authorities its listener signs what it reads with: they reach it from the
// attempt's Secret, as a file only its container mounts, which Node is told to add to its roots. The
// worker and the attestor reach nothing the listener reads, and trust what their image does.
func TestOnlyASessionsAgentTrustsItsListenersAuthorities(t *testing.T) {
	pin := pinned(t)
	pod, secret, _ := launchedSession(t, false, pin)
	agent := container(t, pod, "agent")
	if envOf(agent)["NODE_EXTRA_CA_CERTS"] != podAuthorities+"/authorities.pem" {
		t.Errorf("the agent's Node adds %q to its roots", envOf(agent)["NODE_EXTRA_CA_CERTS"])
	}
	volumes := map[string]corev1.Volume{}
	for _, v := range pod.Volumes {
		volumes[v.Name] = v
	}
	mounts := func(c corev1.Container) bool {
		return slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool {
			v := volumes[m.Name]
			return m.MountPath == podAuthorities || v.Secret != nil && slices.ContainsFunc(v.Secret.Items,
				func(i corev1.KeyToPath) bool { return i.Key == authoritiesKey })
		})
	}
	v := volumes["egress"]
	if !mounts(agent) || v.Secret == nil || v.Secret.SecretName != secret.Name ||
		!reflect.DeepEqual(v.Secret.Items, []corev1.KeyToPath{{Key: authoritiesKey, Path: "authorities.pem"}}) {
		t.Errorf("the agent does not mount the authorities alone from the attempt's Secret: %+v", v)
	}
	if string(secret.Data[authoritiesKey]) != string(pin.Authorities) {
		t.Error("the attempt's Secret does not hold the authorities its listener published")
	}
	for _, name := range []string{"worker", "attestor"} {
		c := container(t, pod, name)
		if mounts(c) {
			t.Errorf("the %s mounts the listener's authorities", name)
		}
		for _, trust := range []string{"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR", "GIT_SSL_CAINFO",
			"CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "AWS_CA_BUNDLE"} {
			if value, ok := envOf(c)[trust]; ok {
				t.Errorf("the %s trusts %s=%s", name, trust, value)
			}
		}
	}
}

// An authority's key never leaves its listener: a session's pod is handed the certificates alone, and
// nothing a launch makes, its Secret, a ConfigMap or any container's variable, carries a private key
// but the attempt's own, which the attestor alone reads.
func TestAnAuthorityReachesASessionsPodAsItsCertificatesAlone(t *testing.T) {
	pod, secret, client := launchedSession(t, false, pinned(t))
	rest := secret.Data[authoritiesKey]
	blocks := 0
	for {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		blocks++
		if block.Type != "CERTIFICATE" {
			t.Errorf("the session's Secret holds a %s among its listener's authorities", block.Type)
		}
	}
	if blocks != 2 || strings.TrimSpace(string(rest)) != "" {
		t.Errorf("the session's Secret holds %d certificates and %q beside them; want the current and next authority's",
			blocks, rest)
	}
	for key, value := range secret.Data {
		if key != AttemptKeySecret && strings.Contains(string(value), "PRIVATE KEY") {
			t.Errorf("the session's Secret holds a private key under %s", key)
		}
	}
	if maps, err := client.CoreV1().ConfigMaps("abom").List(context.Background(), metav1.ListOptions{}); err != nil ||
		len(maps.Items) != 0 {
		t.Errorf("launching a session made %d ConfigMaps: %v", len(maps.Items), err)
	}
	for _, c := range append(slices.Clone(pod.InitContainers), pod.Containers...) {
		for _, e := range c.Env {
			if strings.Contains(e.Value, "PRIVATE KEY") || strings.Contains(e.Value, "CERTIFICATE") {
				t.Errorf("the %s's %s carries key material in the Job's spec", c.Name, e.Name)
			}
			if r := e.ValueFrom; r != nil && r.SecretKeyRef != nil && r.SecretKeyRef.Key == authoritiesKey {
				t.Errorf("the %s reads the authorities into %s", c.Name, e.Name)
			}
		}
	}
}

// The agent runs whatever the model asks of its tools, so it holds no identity: nothing it mounts is a
// SPIFFE identity, the grant, the decision bundle or the attestor's socket, sealed or not.
func TestASessionsAgentMountsNoIdentity(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		pod, agent, _ := sessionPod(t, sealed)
		volumes := map[string]corev1.Volume{}
		for _, v := range pod.Volumes {
			volumes[v.Name] = v
		}
		for _, m := range agent.VolumeMounts {
			v := volumes[m.Name]
			if v.CSI != nil || slices.Contains([]string{"spiffe", "grant", "trust", "attest"}, m.Name) {
				t.Errorf("sealed %v: the agent mounts %s at %s", sealed, m.Name, m.MountPath)
			}
		}
	}
}

// A session's pod runs the Copilot CLI as a sidecar the worker waits on, unable to write its own
// root or keep a capability, and gives the worker time to report before the pod is killed.
func TestASessionsPodRunsItsAgentAsASidecarTheWorkerWaitsOn(t *testing.T) {
	pod, agent, _ := sessionPod(t, false)
	if agent.RestartPolicy == nil || *agent.RestartPolicy != corev1.ContainerRestartPolicyAlways ||
		agent.StartupProbe == nil || agent.StartupProbe.TCPSocket == nil ||
		agent.StartupProbe.TCPSocket.Port.IntValue() != AgentPort {
		t.Errorf("the agent is not a sidecar the worker waits on: %+v", agent)
	}
	if agent.SecurityContext == nil || agent.SecurityContext.ReadOnlyRootFilesystem == nil ||
		!*agent.SecurityContext.ReadOnlyRootFilesystem || len(agent.SecurityContext.Capabilities.Drop) == 0 {
		t.Error("the agent may write its root filesystem or keeps capabilities")
	}
	if pod.TerminationGracePeriodSeconds == nil || *pod.TerminationGracePeriodSeconds < 30 {
		t.Error("the worker is given no time to report before its pod is killed")
	}
}

// Only the agent holds the session's Copilot token, and it holds nothing of the object store; both
// read the token the agent admits the worker with from the Job's Secret, and the agent reaches out
// only through the egress proxy.
func TestOnlyASessionsAgentHoldsItsCopilotToken(t *testing.T) {
	_, agent, worker := sessionPod(t, false)
	fromSecret := func(c corev1.Container, name string) bool {
		for _, e := range c.Env {
			if e.Name == name {
				return e.Value == "" && e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil &&
					e.ValueFrom.SecretKeyRef.Key == name
			}
		}
		return false
	}
	if !fromSecret(agent, CopilotTokenSecret) || !fromSecret(agent, AgentConnectionSecret) ||
		!fromSecret(worker, AgentConnectionSecret) {
		t.Error("the tokens do not reach the containers that need them from the Secret")
	}
	for _, e := range worker.Env {
		if e.Name == CopilotTokenSecret {
			t.Error("the worker holds the session's Copilot token")
		}
	}
	if len(agent.EnvFrom) != 0 {
		t.Error("the agent holds the object store's credentials")
	}
	env := map[string]string{}
	for _, e := range agent.Env {
		env[e.Name] = e.Value
	}
	if _, ok := env["ABOM_S3_BUCKET"]; ok || env["HTTPS_PROXY"] != "http://10.244.1.7:3128" ||
		!strings.Contains(env["NO_PROXY"], "127.0.0.1") {
		t.Errorf("the agent's environment is %v", env)
	}
}

// The agent's CLI starts ql-mcp with its own environment, and the worker's session configuration gives
// blank each secret it names: whatever the pod hands the agent from the session's Secret must be one.
func TestEverySecretTheAgentHoldsIsOneQLMCPIsGivenBlank(t *testing.T) {
	_, agent, _ := sessionPod(t, false)
	for _, e := range agent.Env {
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil && !slices.Contains(harness.CLISecrets, e.Name) {
			t.Errorf("the agent holds %s from the session's Secret, which ql-mcp would be handed", e.Name)
		}
	}
}

// The agent shares the pack and the scratch directory with the worker, at the same paths, and none of
// the grant, the decision bundle, the worker's identity or its /tmp.
func TestASessionsAgentSharesOnlyThePackAndScratch(t *testing.T) {
	_, agent, worker := sessionPod(t, false)
	mounts := func(c corev1.Container) map[string]corev1.VolumeMount {
		out := map[string]corev1.VolumeMount{}
		for _, m := range c.VolumeMounts {
			out[m.MountPath] = m
		}
		return out
	}
	am, wm := mounts(agent), mounts(worker)
	for _, path := range []string{podGrant, podTrust, podSVID, podAttest} {
		if _, ok := am[path]; ok {
			t.Errorf("the agent mounts %s", path)
		}
	}
	for _, path := range []string{"/var/lib/abom/custom-queries", podWork} {
		if am[path].Name == "" || am[path].Name != wm[path].Name || am[path].SubPath != wm[path].SubPath {
			t.Errorf("the agent and the worker do not share %s: %+v and %+v", path, am[path], wm[path])
		}
	}
	if am[podTemp].Name == "" || am[podTemp].Name == wm[podTemp].Name {
		t.Error("the agent and the worker share a /tmp")
	}
}

// A draft's agent is offered ABOM's tools and nothing else, so a sealed session's agent reads the pack
// and writes nowhere the worker reads: it can leave no link or pipe there for the worker to follow.
func TestASealedSessionsAgentWritesNothingTheWorkerReads(t *testing.T) {
	_, agent, worker := sessionPod(t, true)
	for _, m := range agent.VolumeMounts {
		if !m.ReadOnly && m.MountPath != podTemp {
			t.Errorf("a sealed session's agent writes %s", m.MountPath)
		}
	}
	shared := false
	for _, m := range agent.VolumeMounts {
		shared = shared || m.MountPath == "/var/lib/abom/custom-queries" && m.ReadOnly
	}
	for _, m := range worker.VolumeMounts {
		if m.MountPath == "/var/lib/abom/custom-queries" && m.ReadOnly {
			t.Error("a sealed session's worker cannot write the pack")
		}
	}
	if !shared {
		t.Errorf("a sealed session's agent does not read the pack: %+v", agent.VolumeMounts)
	}
}

// A worker reading a simulated GitHub trusts its authority and nothing else: git and the worker's own
// reads verify the simulator, and could reach no real GitHub if a URL named one. The attestor, which
// reads no GitHub, is unchanged, and a worker without an authority trusts what its image does.
func TestAWorkerReadingASimulatedGitHubTrustsItsAuthorityAlone(t *testing.T) {
	k := &Kubernetes{Client: fake.NewSimpleClientset(), Namespace: "abom", Image: "abom:dev", Pool: "discovery",
		Deadline: time.Hour}
	plain := k.job("abom-discovery-0123", map[string]string{}, Launch{}, nil).Spec.Template.Spec
	k.Authority = "abom-sim-ca"
	pod := k.job("abom-discovery-0123", map[string]string{}, Launch{}, nil).Spec.Template.Spec
	worker, attestor := container(t, pod, "worker"), container(t, pod, "attestor")
	env := map[string]string{}
	for _, e := range worker.Env {
		env[e.Name] = e.Value
	}
	if env["SSL_CERT_FILE"] != "/etc/abom/authority/ca.crt" || env["GIT_SSL_CAINFO"] != "/etc/abom/authority/ca.crt" {
		t.Errorf("the worker trusts SSL_CERT_FILE=%q, GIT_SSL_CAINFO=%q", env["SSL_CERT_FILE"], env["GIT_SSL_CAINFO"])
	}
	mounted := slices.ContainsFunc(worker.VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == "authority" && m.MountPath == "/etc/abom/authority" && m.ReadOnly
	})
	volume := slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool {
		return v.Name == "authority" && v.ConfigMap != nil && v.ConfigMap.Name == "abom-sim-ca"
	})
	if !mounted || !volume {
		t.Errorf("the authority is mounted %v from the ConfigMap %v", mounted, volume)
	}
	for _, c := range []corev1.Container{attestor, container(t, plain, "worker")} {
		for _, e := range c.Env {
			if e.Name == "SSL_CERT_FILE" || e.Name == "GIT_SSL_CAINFO" {
				t.Errorf("%s trusts %s=%s", c.Name, e.Name, e.Value)
			}
		}
	}
	if slices.ContainsFunc(plain.Volumes, func(v corev1.Volume) bool { return v.Name == "authority" }) {
		t.Error("a pool with no authority mounts one")
	}
}

// Every Job is made and deleted through one client, whose own rate limiter holds requests back before
// the API server sees them. That wait is invisible to the API server, so the client measures it, beside
// each request's latency and how it was answered.
func TestTheKubernetesClientMeasuresItsOwnThrottleAndItsRequests(t *testing.T) {
	MeasureKubernetesClient()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
	}))
	defer api.Close()
	client, err := kubernetes.NewForConfig(&rest.Config{Host: api.URL, QPS: 1000, Burst: 1000})
	if err != nil {
		t.Fatal(err)
	}
	throttled, _ := gathered(t, "abom_kube_rate_limiter_seconds", "verb", "GET")
	requested, _ := gathered(t, "abom_kube_request_seconds", "verb", "GET")
	answered, _ := gathered(t, "abom_kube_requests_total", "code", "404", "method", "GET")

	for range 3 {
		_, _ = client.BatchV1().Jobs("abom").Get(context.Background(), "nothing", metav1.GetOptions{})
	}

	if got, _ := gathered(t, "abom_kube_rate_limiter_seconds", "verb", "GET"); got-throttled != 3 {
		t.Errorf("waits on the client's limiter observed %v times, want 3", got-throttled)
	}
	if got, _ := gathered(t, "abom_kube_request_seconds", "verb", "GET"); got-requested != 3 {
		t.Errorf("request latencies observed %v times, want 3", got-requested)
	}
	if got, _ := gathered(t, "abom_kube_requests_total", "code", "404", "method", "GET"); got-answered != 3 {
		t.Errorf("404 answers counted %v times, want 3", got-answered)
	}
}
