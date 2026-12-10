package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/metrics"

	"github.com/advanced-security/codeql-abom/internal/audit"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// Paths inside a worker pod.
const (
	podGrant = "/var/run/abom/grant"
	podTrust = "/etc/abom/trust"
	podSVID  = "/var/run/secrets/spiffe.io"
	podWork  = "/scratch"
	// podTemp is where CodeQL's JVM keeps its own files; nothing else beyond podWork is writable.
	podTemp = "/tmp"
	// podAttest holds the socket a worker reaches its attestor on, which only the two mount.
	podAttest = "/var/run/abom/attest"
)

// podAttestor is the socket a worker reaches its attestor on.
const podAttestor = podAttest + "/attestor.sock"

// Kubernetes launches each attempt as a Job in one namespace, running the pool's ServiceAccount
// with its SPIFFE identity mounted by csi-driver-spiffe. The grant, the attempt's key and any lent
// token travel in a Secret the Job owns from the moment the Secret exists, so all go when the Job does.
// Every pod runs an attestor beside its worker, which alone holds the grant, the decision bundle, the
// identity, the attempt's key and the object store; the worker holds only a token it reads with.
type Kubernetes struct {
	Client    kubernetes.Interface
	Namespace string
	Image     string
	// PullPolicy is when a node pulls Image for the worker and the attestor, and a session's agent its
	// own; empty is Kubernetes' default for its tag.
	PullPolicy corev1.PullPolicy
	Pool       string
	// Instance is the release the Jobs belong to, so two releases in one namespace each reap and
	// admit only their own; empty labels none.
	Instance       string
	ServiceAccount string
	// TrustConfigMap holds trust.json, the decision point's bundle the worker verifies its grant with.
	TrustConfigMap string
	// Env and EnvFrom carry the object store's configuration and credentials, to the attestor alone.
	Env       []corev1.EnvVar
	EnvFrom   []corev1.EnvFromSource
	Resources corev1.ResourceRequirements
	// AttestorResources are the attestor's, with room to hold the largest output a worker hands it.
	AttestorResources corev1.ResourceRequirements
	// PriorityClass ranks attempts below the coordinator and the database, so under pressure the
	// scheduler and the kubelet give way with analysis first.
	PriorityClass string
	// Placement is where attempts run.
	Placement Placement
	// Authority names a ConfigMap holding ca.crt, the one certificate authority a worker then trusts:
	// a simulated GitHub's. Empty trusts what the image does.
	Authority string
	Deadline  time.Duration
	// Args are added to the worker command, such as CodeQL's thread and RAM budget.
	Args []string
	// Agent, where set, runs the Copilot CLI beside the worker of every pod: a pool of sessions.
	Agent *Agent
	// Proxy is the pool's own listener of the egress proxy, as a URL, which the worker and the attestor
	// reach out through unless the launch pins one; NoProxy are the hosts beside the pod's loopback they
	// reach directly, such as an object store inside the cluster. Empty names none.
	Proxy   string
	NoProxy []string
	// Resolve looks up a host a session's pod reaches directly, which has no DNS of its own; nil is this
	// process's resolver.
	Resolve func(ctx context.Context, host string) ([]string, error)

	// watch is what Watch started, which Wait and Cleanup read the pool's Jobs and pods from.
	watch *watch
	// asked holds the attempts Stop was called for.
	asked sync.Map
}

// Placement is the nodes a cluster set aside for attempts: what an attempt's pod selects and the
// taints it tolerates. Empty places it wherever the scheduler finds room.
type Placement struct {
	NodeSelector map[string]string   `json:"nodeSelector,omitempty"`
	Tolerations  []corev1.Toleration `json:"tolerations,omitempty"`
}

// proxyEnv tells a container to reach out through proxy, in both spellings tools read, and to reach
// the pod's loopback and direct as they are.
func proxyEnv(proxy string, direct ...string) []corev1.EnvVar {
	if proxy == "" {
		return nil
	}
	hosts := strings.Join(append([]string{"127.0.0.1", "localhost"}, direct...), ",")
	var env []corev1.EnvVar
	for name, value := range map[string]string{"HTTPS_PROXY": proxy, "HTTP_PROXY": proxy, "NO_PROXY": hosts} {
		env = append(env, corev1.EnvVar{Name: name, Value: value}, corev1.EnvVar{Name: strings.ToLower(name), Value: value})
	}
	slices.SortFunc(env, func(a, b corev1.EnvVar) int { return strings.Compare(a.Name, b.Name) })
	return env
}

// fromSecret is the variable key, read from the attempt's Secret name.
func fromSecret(name, key string) corev1.EnvVar {
	return corev1.EnvVar{Name: key, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key}}}
}

// restricted is every container's: no privilege to gain, no capability and no root filesystem to write.
func restricted() *corev1.SecurityContext {
	no, yes := false, true
	return &corev1.SecurityContext{AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes,
		Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
}

// AgentPort is where a session pod's Copilot CLI serves its worker, on the pod's loopback.
const AgentPort = 7777

// AgentURLVariable is the variable a session pod's worker reads where its agent serves from.
const AgentURLVariable = "ABOM_AGENT_URL"

// Agent is the Copilot CLI a session pod runs beside its worker. It holds the session's Copilot
// token and nothing the worker holds, and reaches out only through the listener of the egress proxy
// the session is pinned to.
type Agent struct {
	// Workspace is the coordinator's pack, which both containers see at that path: every path the
	// worker hands the agent is one the coordinator lands from.
	Workspace string
	// Command starts the CLI; the flags that make it serve the worker follow it.
	Command []string
	// Image runs the CLI; empty is the worker's.
	Image     string
	Resources corev1.ResourceRequirements
}

// Where a session's Secret holds the certificates of its listener's authorities, and where its agent
// reads them.
const (
	authoritiesKey = "egress-authorities.pem"
	podAuthorities = "/etc/abom/egress"
)

func (k *Kubernetes) name(attempt string) string {
	return "abom-" + k.Pool + "-" + attempt[:min(len(attempt), 16)]
}

func (k *Kubernetes) Start(ctx context.Context, l Launch) error {
	grant, err := json.Marshal(l.Grant)
	if err != nil {
		return err
	}
	name := k.name(l.Attempt)
	labels := k.poolLabels()
	labels[attemptLabel] = l.Attempt
	data := map[string][]byte{"grant.json": grant}
	for key, value := range l.Secrets {
		data[key] = []byte(value)
	}
	var aliases []corev1.HostAlias
	if k.Agent != nil {
		if l.Egress.Proxy == "" || len(l.Egress.Authorities) == 0 {
			return errors.New("a session's pod reaches out only through the egress listener it is pinned to, and none was pinned")
		}
		data[authoritiesKey] = l.Egress.Authorities
		if aliases, err = k.hostAliases(ctx); err != nil {
			return err
		}
	}
	// Suspended until its Secret exists, so the Secret can be made already owned by the Job.
	job, err := k.Client.BatchV1().Jobs(k.Namespace).Create(ctx, k.job(name, labels, l, aliases), metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("creating the worker job: %w", err)
	}
	abandon := func() { _ = k.remove(context.WithoutCancel(ctx), name) }
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.Namespace, Labels: labels,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID}}},
		Data: data}
	if _, err := k.Client.CoreV1().Secrets(k.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		abandon()
		return fmt.Errorf("creating the attempt's secret: %w", err)
	}
	resume := []byte(`{"spec":{"suspend":false}}`)
	if _, err := k.Client.BatchV1().Jobs(k.Namespace).Patch(ctx, name, types.MergePatchType, resume, metav1.PatchOptions{}); err != nil {
		abandon()
		return fmt.Errorf("starting the worker job: %w", err)
	}
	return nil
}

// directHost is a host's name a session's pod can be told the address of: no suffix, wildcard or range.
var directHost = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

// hostAliases are what a session's pod reaches directly, as this process resolves them, since the pod
// has no DNS of its own: each name in NoProxy at each of its addresses. An address is reached as it is. An
// object store of its own that the SDK addresses at the bucket's name under the endpoint's host is
// answered there too, at the endpoint's addresses, since no DNS knows that name to look it up.
func (k *Kubernetes) hostAliases(ctx context.Context) ([]corev1.HostAlias, error) {
	resolve := k.Resolve
	if resolve == nil {
		resolve = net.DefaultResolver.LookupHost
	}
	found := map[string][]string{}
	lookup := func(host string) ([]string, error) {
		if addrs, ok := found[host]; ok {
			return addrs, nil
		}
		addrs, err := resolve(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolving %s, which a session's pod reaches directly and cannot look up: %w", host, err)
		}
		found[host] = addrs
		return addrs, nil
	}
	named := map[string][]string{}
	direct := map[string]bool{}
	name := func(host string, of string) error {
		addrs, err := lookup(of)
		if err != nil {
			return err
		}
		for _, addr := range addrs {
			named[addr] = append(named[addr], host)
		}
		return nil
	}
	for _, entry := range k.NoProxy {
		host := entry
		if h, _, err := net.SplitHostPort(entry); err == nil {
			host = h
		}
		if _, err := netip.ParseAddr(host); err == nil || !directHost.MatchString(host) {
			continue
		}
		direct[host] = true
		if err := name(host, host); err != nil {
			return nil, err
		}
	}
	env := map[string]string{}
	for _, e := range k.Env {
		env[e.Name] = e.Value
	}
	if virtual, host := S3VirtualHost(env["ABOM_S3_ENDPOINT"], env["ABOM_S3_BUCKET"], env["ABOM_S3_PATH_STYLE"] == "true"); virtual != "" &&
		direct[host] {
		if err := name(virtual, host); err != nil {
			return nil, err
		}
	}
	var out []corev1.HostAlias
	for _, addr := range slices.Sorted(maps.Keys(named)) {
		out = append(out, corev1.HostAlias{IP: addr, Hostnames: slices.Compact(slices.Sorted(slices.Values(named[addr])))})
	}
	return out, nil
}

func (k *Kubernetes) job(name string, labels map[string]string, l Launch, aliases []corev1.HostAlias) *batchv1.Job {
	no, yes := false, true
	uid := int64(10001)
	deadline := int64(k.Deadline / time.Second)
	ttl := int32(600)
	backoff := int32(0)
	proxy := k.Proxy
	if l.Egress.Proxy != "" {
		proxy = l.Egress.Proxy
	}
	// The lock every CodeQL invocation takes is made in the user's cache directory, beneath the
	// read-only HOME unless it is moved.
	env := append([]corev1.EnvVar{{Name: "XDG_CACHE_HOME", Value: podTemp + "/cache"}}, proxyEnv(proxy, k.NoProxy...)...)
	if _, ok := l.Secrets[TokenSecret]; ok {
		env = append(env, fromSecret(name, TokenSecret))
	}
	args := append([]string{"worker", "--attestor", podAttestor, "--work-dir", podWork}, k.Args...)
	always := corev1.ContainerRestartPolicyAlways
	attestor := corev1.Container{
		Name: "attestor", Image: k.Image, ImagePullPolicy: k.PullPolicy, RestartPolicy: &always,
		Args: []string{"attestor", "--grant", podGrant + "/grant.json", "--trust", podTrust, "--svid", podSVID,
			"--socket", podAttestor},
		Env:                      append(append(slices.Clone(k.Env), proxyEnv(proxy, k.NoProxy...)...), fromSecret(name, AttemptKeySecret)),
		EnvFrom:                  k.EnvFrom,
		Resources:                k.AttestorResources,
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError, SecurityContext: restricted(),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "grant", MountPath: podGrant, ReadOnly: true},
			{Name: "trust", MountPath: podTrust, ReadOnly: true},
			{Name: "spiffe", MountPath: podSVID, ReadOnly: true},
			{Name: "attest", MountPath: podAttest},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			Suspend:      &yes,
			BackoffLimit: &backoff, ActiveDeadlineSeconds: &deadline, TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				// A cloud role on the pool's ServiceAccount is injected into every container but these, and
				// no autoscaler takes the node from under an attempt, which is never retried.
				ObjectMeta: metav1.ObjectMeta{Labels: labels,
					Annotations: map[string]string{"eks.amazonaws.com/skip-containers": "worker,agent",
						"cluster-autoscaler.kubernetes.io/safe-to-evict": "false", "karpenter.sh/do-not-disrupt": "true"}},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           k.ServiceAccount,
					PriorityClassName:            k.PriorityClass,
					NodeSelector:                 k.Placement.NodeSelector,
					Tolerations:                  k.Placement.Tolerations,
					AutomountServiceAccountToken: &no,
					EnableServiceLinks:           &no,
					SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: &yes, RunAsUser: &uid, RunAsGroup: &uid,
						FSGroup: &uid, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
					InitContainers: []corev1.Container{attestor},
					Containers: []corev1.Container{{
						Name: "worker", Image: k.Image, ImagePullPolicy: k.PullPolicy, Args: args, Env: env,
						Resources:                k.Resources,
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
						SecurityContext:          restricted(),
						VolumeMounts: []corev1.VolumeMount{
							{Name: "scratch", MountPath: podWork},
							{Name: "tmp", MountPath: podTemp},
							{Name: "attest", MountPath: podAttest},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "grant", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: name,
							Items: []corev1.KeyToPath{{Key: "grant.json", Path: "grant.json"}}}}},
						{Name: "trust", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: k.TrustConfigMap}}}},
						{Name: "spiffe", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
							Driver: "spiffe.csi.cert-manager.io", ReadOnly: &yes}}},
						{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "attest", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
				},
			},
		},
	}
	if k.Authority != "" {
		k.withAuthority(&job.Spec.Template.Spec)
	}
	if k.Agent != nil {
		k.withAgent(&job.Spec.Template.Spec, name, l, aliases)
	}
	return job
}

// podAuthority is where a worker reads the authority it trusts.
const podAuthority = "/etc/abom/authority"

// withAuthority makes the worker trust Authority's certificate alone, for git and its own reads. The
// attestor reads no GitHub and keeps the image's.
func (k *Kubernetes) withAuthority(pod *corev1.PodSpec) {
	worker := &pod.Containers[0]
	ca := podAuthority + "/ca.crt"
	worker.Env = append(worker.Env, corev1.EnvVar{Name: "SSL_CERT_FILE", Value: ca},
		corev1.EnvVar{Name: "GIT_SSL_CAINFO", Value: ca})
	worker.VolumeMounts = append(worker.VolumeMounts,
		corev1.VolumeMount{Name: "authority", MountPath: podAuthority, ReadOnly: true})
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "authority", VolumeSource: corev1.VolumeSource{
		ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: k.Authority}}}})
}

// withAgent runs the Copilot CLI beside the worker, as a native sidecar the worker starts after. A sealed
// session's agent reads the pack and writes nowhere the worker reads, which is everywhere it needs.
//
// The pod has no DNS: a lookup fails at once rather than being a way out the proxy never sees, and
// what it reaches directly is in its hosts file. The agent alone trusts the authorities of the listener
// it is pinned to, reading them from the attempt's Secret.
func (k *Kubernetes) withAgent(pod *corev1.PodSpec, secret string, l Launch, aliases []corev1.HostAlias) {
	pod.DNSPolicy = corev1.DNSNone
	pod.DNSConfig = &corev1.PodDNSConfig{Nameservers: []string{"127.0.0.1"}}
	pod.HostAliases = aliases
	always := corev1.ContainerRestartPolicyAlways
	grace := int64(60)
	pack := corev1.VolumeMount{Name: "scratch", MountPath: k.Agent.Workspace, SubPath: "pack"}
	worker := &pod.Containers[0]
	worker.Env = append(worker.Env, fromSecret(secret, AgentConnectionSecret),
		corev1.EnvVar{Name: AgentURLVariable, Value: fmt.Sprintf("127.0.0.1:%d", AgentPort)})
	worker.VolumeMounts = append(worker.VolumeMounts, pack)
	image := k.Agent.Image
	if image == "" {
		image = k.Image
	}
	command := k.Agent.Command
	if len(command) == 0 {
		command = []string{"copilot"}
	}
	args := append(slices.Clone(command[1:]), "--headless", "--no-auto-update",
		"--port", fmt.Sprint(AgentPort), "--auth-token-env", CopilotTokenSecret, "--no-auto-login")
	// Node reads the proxy variables only when asked to, and adds NODE_EXTRA_CA_CERTS to its roots.
	env := append([]corev1.EnvVar{fromSecret(secret, CopilotTokenSecret), fromSecret(secret, AgentConnectionSecret),
		{Name: "COPILOT_HOME", Value: podTemp + "/copilot"}, {Name: "COPILOT_DISABLE_KEYTAR", Value: "1"},
		{Name: "XDG_CACHE_HOME", Value: podTemp + "/cache"}, {Name: "NODE_USE_ENV_PROXY", Value: "1"},
		{Name: "NODE_EXTRA_CA_CERTS", Value: podAuthorities + "/authorities.pem"}}, proxyEnv(l.Egress.Proxy)...)
	pod.InitContainers = append(pod.InitContainers, corev1.Container{
		Name: "agent", Image: image, ImagePullPolicy: k.PullPolicy, Command: command[:1], Args: args, Env: env,
		Resources: k.Agent.Resources, RestartPolicy: &always,
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		StartupProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{
			Host: "127.0.0.1", Port: intstr.FromInt32(AgentPort)}}, PeriodSeconds: 1, FailureThreshold: 120},
		SecurityContext: restricted(),
		VolumeMounts:    agentMounts(pack, l.Sealed),
	})
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "agent-tmp",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		corev1.Volume{Name: "egress", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: secret, Items: []corev1.KeyToPath{{Key: authoritiesKey, Path: "authorities.pem"}}}}})
	pod.TerminationGracePeriodSeconds = &grace
}

// agentMounts are what a session's agent mounts: the pack, its own /tmp, the scratch it shares with
// the worker, and its listener's authorities; sealed, the pack read-only and no scratch.
func agentMounts(pack corev1.VolumeMount, sealed bool) []corev1.VolumeMount {
	own := corev1.VolumeMount{Name: "agent-tmp", MountPath: podTemp}
	trusted := corev1.VolumeMount{Name: "egress", MountPath: podAuthorities, ReadOnly: true}
	if sealed {
		pack.ReadOnly = true
		return []corev1.VolumeMount{pack, own, trusted}
	}
	return []corev1.VolumeMount{{Name: "scratch", MountPath: podWork}, pack, own, trusted}
}

// Wait waits for the Job to succeed or fail, reading it and its pod as the watch saw them and waking
// when either changes, and names the worker's own last words on failure.
func (k *Kubernetes) Wait(ctx context.Context, attempt string) error {
	if k.watch == nil {
		return errors.New("the pool's Jobs are not watched")
	}
	name := k.name(attempt)
	changed, done := k.watch.await(attempt)
	defer done()
	for {
		job, err := k.readJob(ctx, name)
		if err != nil {
			return fmt.Errorf("reading job %s: %w", name, err)
		}
		if suspended(job) {
			// A Job is made suspended and resumed once its Secret exists, and the watch can still hold
			// it as made: whether it is suspended is the API server's to say.
			if job, err = k.Client.BatchV1().Jobs(k.Namespace).Get(ctx, name, metav1.GetOptions{}); err != nil {
				return fmt.Errorf("reading job %s: %w", name, err)
			}
		}
		switch {
		case job.Status.Succeeded > 0:
			return k.ended(ctx, job, attempt, nil)
		case job.Status.Failed > 0 || jobFailed(job):
			return k.ended(ctx, job, attempt, fmt.Errorf("job %s failed: %s", name, k.lastWords(attempt)))
		case k.stopped(job, attempt):
			jobsSettled.WithLabelValues(k.Pool, "stopped").Inc()
			return errStopped
		case !k.stopping(job, attempt):
			if ended, err := k.workerEnded(attempt); ended {
				if err != nil {
					err = fmt.Errorf("job %s failed: %w", name, err)
				}
				return k.ended(ctx, job, attempt, err)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		case <-time.After(watchRecheck):
		}
	}
}

// ended counts an attempt's Job as it ended, and where a finished one's time went.
func (k *Kubernetes) ended(ctx context.Context, job *batchv1.Job, attempt string, failed error) error {
	if failed != nil {
		jobsSettled.WithLabelValues(k.Pool, "failed").Inc()
		return failed
	}
	jobsSettled.WithLabelValues(k.Pool, "succeeded").Inc()
	k.timeStages(ctx, job, attempt, time.Now())
	return nil
}

// Stop suspends the attempt's Job, which sends its pod SIGTERM and gives the worker the pod's grace
// period to report what it did; Wait then answers errStopped once the pod is gone.
func (k *Kubernetes) Stop(ctx context.Context, attempt string) error {
	k.asked.Store(attempt, true)
	suspend := []byte(`{"spec":{"suspend":true}}`)
	_, err := k.Client.BatchV1().Jobs(k.Namespace).Patch(ctx, k.name(attempt), types.MergePatchType, suspend, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("stopping job %s: %w", k.name(attempt), err)
	}
	return nil
}

// stopped reports whether a Job Stop suspended has no pod left: its worker has finished, whatever it
// managed to do.
func (k *Kubernetes) stopped(job *batchv1.Job, attempt string) bool {
	return suspended(job) && len(k.attemptPods(attempt)) == 0
}

// stopping reports whether the attempt was asked to stop: a worker told to stop may end cleanly, and
// has still not finished what it was given.
func (k *Kubernetes) stopping(job *batchv1.Job, attempt string) bool {
	_, asked := k.asked.Load(attempt)
	return asked || suspended(job)
}

func suspended(job *batchv1.Job) bool { return job.Spec.Suspend != nil && *job.Spec.Suspend }

// workerEnded reports whether the attempt's worker container has ended, and its last words if it failed.
func (k *Kubernetes) workerEnded(attempt string) (bool, error) {
	for _, pod := range k.attemptPods(attempt) {
		for _, c := range pod.Status.ContainerStatuses {
			if t := c.State.Terminated; c.Name == "worker" && t != nil {
				if t.ExitCode == 0 {
					return true, nil
				}
				return true, errors.New(said(t))
			}
		}
	}
	return false, nil
}

// lastWords is what the attempt's worker said as it ended, or another container of its pod where the
// worker said nothing, or the pod's phase.
func (k *Kubernetes) lastWords(attempt string) string {
	pods := k.attemptPods(attempt)
	if len(pods) == 0 {
		return "no pod to read"
	}
	words := string(pods[0].Status.Phase)
	ended := false
	for _, s := range pods[0].Status.ContainerStatuses {
		if t := s.State.Terminated; t != nil && (!ended || s.Name == "worker") {
			words, ended = said(t), true
		}
	}
	return words
}

// said is what a container said as it ended: the kubelet's tail of its log on failure, clipped keeping
// its end, where CodeQL says why it failed.
func said(t *corev1.ContainerStateTerminated) string {
	return strings.TrimSpace(fmt.Sprintf("%s (exit %d): %s", t.Reason, t.ExitCode,
		audit.Clip(strings.TrimSpace(t.Message), maxReason)))
}

func jobFailed(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

var jobsSettled = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{
	Name: "abom_jobs_total", Help: "Attempts' Jobs as the coordinator saw them end: succeeded, failed or stopped.",
}, []string{"pool", "outcome"})

// timeStages records where a finished Job's time went outside its worker, read once from its pod: the
// Job controller making the pod, the scheduler placing it, its containers starting, and the wait until
// noticed. Kubernetes keeps these times to the second, and a pod it no longer has says nothing.
func (k *Kubernetes) timeStages(ctx context.Context, job *batchv1.Job, attempt string, noticed time.Time) {
	for _, pod := range k.attemptPods(attempt) {
		var worker *corev1.ContainerStateTerminated
		for _, c := range pod.Status.ContainerStatuses {
			if c.Name == "worker" && c.State.Terminated != nil && c.State.Terminated.ExitCode == 0 {
				worker = c.State.Terminated
			}
		}
		if worker == nil {
			continue
		}
		var scheduled time.Time
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue {
				scheduled = c.LastTransitionTime.Time
			}
		}
		created := pod.CreationTimestamp.Time
		telemetry.Stage(ctx, k.Pool, "dispatch", job.CreationTimestamp.Time, created)
		telemetry.Stage(ctx, k.Pool, "pending", created, scheduled)
		telemetry.Stage(ctx, k.Pool, "starting", scheduled, worker.StartedAt.Time)
		// The worker's run is no stage here: it reports its own stages, which this would count twice.
		telemetry.Stage(ctx, k.Pool, "noticed", worker.FinishedAt.Time, noticed)
		return
	}
}

func (k *Kubernetes) poolLabels() map[string]string {
	labels := map[string]string{"app.kubernetes.io/name": "codeql-abom", "app.kubernetes.io/component": "worker",
		"abom.github.com/pool": k.Pool}
	if k.Instance != "" {
		labels["app.kubernetes.io/instance"] = k.Instance
	}
	return labels
}

// Reap deletes the pool's Jobs a previous coordinator left running, and their Secrets by name, as
// Cleanup does, since the token one holds is as live as a running attempt's. Only the coordinator
// holding the lease may call it: their claims were released, so nobody will collect what they produce.
func (k *Kubernetes) Reap(ctx context.Context) (int, error) {
	jobs, err := k.Client.BatchV1().Jobs(k.Namespace).List(ctx,
		metav1.ListOptions{LabelSelector: labels.SelectorFromSet(k.poolLabels()).String()})
	if err != nil {
		return 0, fmt.Errorf("listing the %s pool's jobs: %w", k.Pool, err)
	}
	for i, job := range jobs.Items {
		if err := k.remove(ctx, job.Name); err != nil {
			return i, fmt.Errorf("deleting leftover job %s: %w", job.Name, err)
		}
	}
	return len(jobs.Items), nil
}

// Cleanup deletes the Job, its pod and its Secret, at once unless its worker has ended, in which
// case once its pod has stopped. The Secret is deleted by name as well as by its owner, so the token
// it holds does not wait on garbage collection.
func (k *Kubernetes) Cleanup(ctx context.Context, attempt string) {
	k.asked.Delete(attempt)
	if ended, _ := k.workerEnded(attempt); ended {
		// Its attestor is still stopping, and the kubelet mounts the Secret until the pod has.
		go k.removeOnceStopped(context.WithoutCancel(ctx), attempt)
		return
	}
	_ = k.remove(ctx, k.name(attempt))
}

// removeOnceStopped removes an attempt whose worker ended once its pod has stopped, or after
// podStopGrace whatever it is doing.
func (k *Kubernetes) removeOnceStopped(ctx context.Context, attempt string) {
	wake, done := k.watch.await(attempt)
	defer done()
	grace := time.NewTimer(podStopGrace)
	defer grace.Stop()
	for !k.podsStopped(attempt) {
		select {
		case <-wake:
		case <-grace.C:
			_ = k.remove(ctx, k.name(attempt))
			return
		}
	}
	_ = k.remove(ctx, k.name(attempt))
}

// podsStopped reports whether none of the attempt's pods is still running, as the watch last saw them.
func (k *Kubernetes) podsStopped(attempt string) bool {
	for _, pod := range k.attemptPods(attempt) {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			return false
		}
	}
	return true
}

// remove deletes the Job name, its pod and its Secret; one already gone is no failure.
func (k *Kubernetes) remove(ctx context.Context, name string) error {
	background := metav1.DeletePropagationBackground
	err := k.Client.BatchV1().Jobs(k.Namespace).Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &background})
	if err == nil || apierrors.IsNotFound(err) {
		err = k.Client.CoreV1().Secrets(k.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	}
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

var (
	kubeRequest = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{
		Name: "abom_kube_request_seconds", Help: "Time a request to the Kubernetes API took to answer, by verb.",
		Buckets: telemetry.StageBuckets,
	}, []string{"verb"})
	kubeThrottle = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{
		Name:    "abom_kube_rate_limiter_seconds",
		Help:    "Time a request to the Kubernetes API waited for this process's own rate limiter, which the API server never sees.",
		Buckets: telemetry.StageBuckets,
	}, []string{"verb"})
	kubeAnswers = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{
		Name: "abom_kube_requests_total", Help: "Requests to the Kubernetes API by status code and method.",
	}, []string{"code", "method"})
)

// kubeLatency observes a latency client-go reports by verb alone: a request's URL names Jobs one
// attempt at a time.
type kubeLatency struct{ of *prometheus.HistogramVec }

func (l kubeLatency) Observe(_ context.Context, verb string, _ url.URL, latency time.Duration) {
	l.of.WithLabelValues(verb).Observe(latency.Seconds())
}

type kubeResults struct{}

func (kubeResults) Increment(_ context.Context, code, method, _ string) {
	kubeAnswers.WithLabelValues(code, method).Inc()
}

var measuring sync.Once

// MeasureKubernetesClient serves how long this process's Kubernetes clients wait for the API and for
// their own rate limiter. client-go takes one registration a process, so the first call makes it.
func MeasureKubernetesClient() {
	measuring.Do(func() {
		metrics.Register(metrics.RegisterOpts{
			RequestLatency:     kubeLatency{kubeRequest},
			RateLimiterLatency: kubeLatency{kubeThrottle},
			RequestResult:      kubeResults{},
		})
	})
}
