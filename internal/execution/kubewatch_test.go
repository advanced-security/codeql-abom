package execution

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kwatch "k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/advanced-security/codeql-abom/internal/waittest"
)

// watchedPool starts a pool whose Jobs and pods are watched, once both watches are registered.
func watchedPool(t *testing.T, pool string) (*Kubernetes, *fake.Clientset, context.Context) {
	t.Helper()
	client := fake.NewSimpleClientset()
	registered := watchesRegistered(client, "jobs", "pods")
	k := &Kubernetes{Client: client, Namespace: "abom", Image: "abom:dev", Pool: pool, Deadline: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := k.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	waittest.Until(t, "the watch to watch the pool's Jobs and pods", registered)
	return k, client, ctx
}

// watchesRegistered has the fake register each resource's watch itself, and answers whether every one
// has been: an informer is synced before it watches, and the fake sends a watch only what is written
// after it, where a server resumes from the list.
func watchesRegistered(client *fake.Clientset, resources ...string) func() bool {
	var registered sync.Map
	for _, resource := range resources {
		client.PrependWatchReactor(resource, func(action k8stesting.Action) (bool, kwatch.Interface, error) {
			w, err := client.Tracker().Watch(action.GetResource(), action.GetNamespace())
			if err == nil {
				registered.Store(resource, true)
			}
			return true, w, err
		})
	}
	return func() bool {
		for _, resource := range resources {
			if _, ok := registered.Load(resource); !ok {
				return false
			}
		}
		return true
	}
}

// startWatched starts an attempt and its pod with the worker running, once the watch has seen both and
// seen the Job resumed: a Job it still holds as made suspended is one Wait asks the API server about.
func startWatched(t *testing.T, k *Kubernetes, client *fake.Clientset, ctx context.Context, attempt string) *corev1.Pod {
	t.Helper()
	if err := k.Start(ctx, Launch{Attempt: attempt, Grant: authz.Envelope{PayloadType: authz.PayloadType}}); err != nil {
		t.Fatal(err)
	}
	pod := attemptPod(t, k, client, ctx, attempt, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "worker",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}}}}})
	waittest.Until(t, "the watch to see the attempt's Job resumed and its pod", func() bool {
		job, err := k.watch.jobs.Jobs("abom").Get(k.name(attempt))
		return err == nil && !suspended(job) && len(k.attemptPods(attempt)) == 1
	})
	return pod
}

// attemptPod makes the attempt's pod, in status.
func attemptPod(t *testing.T, k *Kubernetes, client *fake.Clientset, ctx context.Context, attempt string,
	status corev1.PodStatus) *corev1.Pod {
	t.Helper()
	labels := k.poolLabels()
	labels[attemptLabel] = attempt
	pod, err := client.CoreV1().Pods("abom").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: k.name(attempt) + "-x",
		Namespace: "abom", Labels: labels}, Status: status}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return pod
}

// workerEnds has the pod's worker container end with code, saying message.
func workerEnds(t *testing.T, client *fake.Clientset, ctx context.Context, pod *corev1.Pod, code int32, message string) {
	t.Helper()
	pod = pod.DeepCopy()
	now := metav1.Now()
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "worker", State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Reason: "Completed", Message: message,
			StartedAt: metav1.NewTime(now.Add(-time.Minute)), FinishedAt: now}}}}
	if _, err := client.CoreV1().Pods("abom").UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// waitFor runs Wait in the background, answering what it returned.
func waitFor(k *Kubernetes, ctx context.Context, attempt string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- k.Wait(ctx, attempt) }()
	return done
}

func waited(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the worker's end went unnoticed")
		return nil
	}
}

// A pool whose Jobs and pods are watched asks the API server nothing while its workers run: asked for
// on a timer, a hundred attempts' Jobs take the whole of the client's fifty requests a second.
func TestAWatchedPoolAsksTheAPIServerNothingWhileItsWorkersRun(t *testing.T) {
	k, client, ctx := watchedPool(t, "watch-quiet-test")
	attempt := "aaaa0000bbbb1111cccc2222"
	pod := startWatched(t, k, client, ctx, attempt)
	client.ClearActions()

	done := waitFor(k, ctx, attempt)
	workerEnds(t, client, ctx, pod, 0, "")
	if err := waited(t, done); err != nil {
		t.Fatal(err)
	}

	var asked []string
	for _, a := range client.Actions() {
		if a.GetVerb() == "get" || a.GetVerb() == "list" {
			asked = append(asked, a.GetVerb()+" "+a.GetResource().Resource)
		}
	}
	if len(asked) > 0 {
		t.Errorf("waiting on a watched worker asked the API server %d times: %v", len(asked), asked[:min(len(asked), 5)])
	}
}

// A finished Job says where its time went, read once from its pod: the Job controller making the pod,
// the scheduler finding it a node, its containers starting, and the coordinator noticing it finished,
// each how a cluster short of nodes or slow to pull an image shows itself. The worker's own run is not
// one: the worker reports its stages, and a stage around them would count their time twice.
func TestAFinishedJobSaysWhereItsTimeWent(t *testing.T) {
	const pool = "kube-stages-test"
	k, client, ctx := watchedPool(t, pool)
	attempt := "fedcba9876543210fedcba98"
	if err := k.Start(ctx, Launch{Attempt: attempt, Grant: authz.Envelope{PayloadType: authz.PayloadType}}); err != nil {
		t.Fatal(err)
	}
	created := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	job, err := client.BatchV1().Jobs("abom").Get(ctx, k.name(attempt), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	job.CreationTimestamp = metav1.NewTime(created)
	job.Status.Succeeded = 1
	if _, err := client.BatchV1().Jobs("abom").Update(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	at := func(seconds int) metav1.Time {
		return metav1.NewTime(created.Add(time.Duration(seconds) * time.Second))
	}
	labels := k.poolLabels()
	labels[attemptLabel] = attempt
	if _, err := client.CoreV1().Pods("abom").Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: k.name(attempt) + "-x", Namespace: "abom", CreationTimestamp: at(2),
			Labels: labels},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(7)}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "worker", State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, StartedAt: at(22), FinishedAt: at(82)}}}},
		}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	before := map[string][2]float64{}
	for _, stage := range []string{"dispatch", "pending", "starting", "noticed"} {
		n, sum := observedStage(t, pool, stage)
		before[stage] = [2]float64{n, sum}
	}
	waittest.Until(t, "the watch to see the finished Job's pod", func() bool { return len(k.attemptPods(attempt)) == 1 })
	succeeded, _ := gathered(t, "abom_jobs_total", "pool", pool, "outcome", "succeeded")
	tl := &telemetry.Timeline{}

	if err := k.Wait(telemetry.WithTimeline(ctx, tl), attempt); err != nil {
		t.Fatal(err)
	}

	for _, s := range tl.Stages() {
		if s.Start.Before(at(82).Time) && s.End.After(at(22).Time) {
			t.Errorf("the launcher kept %s, from %v to %v, inside the worker's run", s.Stage, s.Start, s.End)
		}
	}
	for stage, want := range map[string]float64{"dispatch": 2, "pending": 5, "starting": 15} {
		if n, sum := observedStage(t, pool, stage); n-before[stage][0] != 1 || sum-before[stage][1] != want {
			t.Errorf("%s: %v observed taking %vs, want one taking %vs", stage, n-before[stage][0], sum-before[stage][1], want)
		}
	}
	if n, sum := observedStage(t, pool, "noticed"); n-before["noticed"][0] != 1 || sum-before["noticed"][1] < 400 {
		t.Errorf("noticed: %v observed taking %vs, want one taking the minutes since the worker finished",
			n-before["noticed"][0], sum-before["noticed"][1])
	}
	if got, _ := gathered(t, "abom_jobs_total", "pool", pool, "outcome", "succeeded"); got-succeeded != 1 {
		t.Errorf("succeeded Jobs rose by %v, want 1", got-succeeded)
	}
}

// A watched worker's attempt is done when its worker's container ends, not when the Job controller
// has seen its attestor stopped too: the attestor wrote the attestation before it answered the worker,
// so there is nothing left to wait for but the seconds a sidecar takes to stop.
func TestAWatchedAttemptIsDoneWhenItsWorkerEnds(t *testing.T) {
	const pool = "watch-done-test"
	k, client, ctx := watchedPool(t, pool)
	attempt := "dddd3333eeee4444ffff5555"
	pod := startWatched(t, k, client, ctx, attempt)
	succeeded, _ := gathered(t, "abom_jobs_total", "pool", pool, "outcome", "succeeded")
	noticed, _ := observedStage(t, pool, "noticed")

	done := waitFor(k, ctx, attempt)
	workerEnds(t, client, ctx, pod, 0, "")

	if err := waited(t, done); err != nil {
		t.Fatalf("a worker that finished was waited on as %v", err)
	}
	if got, _ := gathered(t, "abom_jobs_total", "pool", pool, "outcome", "succeeded"); got-succeeded != 1 {
		t.Errorf("succeeded Jobs rose by %v, want 1", got-succeeded)
	}
	if got, _ := observedStage(t, pool, "noticed"); got-noticed != 1 {
		t.Errorf("the noticed stage was observed %v times, want once", got-noticed)
	}
}

// A failed attempt fails with its worker's own last words, or another container's where the worker
// said nothing, clipped keeping the end of the log the kubelet kept, where CodeQL says why. A pool
// whose attempts fail shows it beside the ones that finished, and reads no stage from a failed pod.
func TestAFailedAttemptSaysWhyInItsLastWords(t *testing.T) {
	const last = "A fatal error occurred: Evaluator heap must be at least 384.00 MiB"
	words := strings.Repeat("[2026-11-28 21:19:28] [PROGRESS] database create> Extracting workflows\n", 40)
	words = words[:2048-len(last)] + last
	for name, fail := range map[string]func(t *testing.T, k *Kubernetes, client *fake.Clientset, ctx context.Context,
		attempt string, pod *corev1.Pod){
		"its worker ended so": func(t *testing.T, _ *Kubernetes, client *fake.Clientset, ctx context.Context, _ string,
			pod *corev1.Pod) {
			workerEnds(t, client, ctx, pod, 2, words)
		},
		"its Job failed, its attestor saying why": func(t *testing.T, k *Kubernetes, client *fake.Clientset,
			ctx context.Context, attempt string, pod *corev1.Pod) {
			pod = pod.DeepCopy()
			pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{Name: "attestor",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error",
					Message: words}}})
			if _, err := client.CoreV1().Pods("abom").UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			waittest.Until(t, "the watch to see the attestor end", func() bool {
				pods := k.attemptPods(attempt)
				return len(pods) == 1 && len(pods[0].Status.ContainerStatuses) == 2
			})
			job, err := client.BatchV1().Jobs("abom").Get(ctx, k.name(attempt), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			job.Status.Failed = 1
			if _, err := client.BatchV1().Jobs("abom").UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool := "watch-failed-" + strings.ReplaceAll(strings.Fields(name)[1], "'", "")
			k, client, ctx := watchedPool(t, pool)
			attempt := "0000aaaa1111bbbb2222cccc"
			pod := startWatched(t, k, client, ctx, attempt)
			failed, _ := gathered(t, "abom_jobs_total", "pool", pool, "outcome", "failed")

			done := waitFor(k, ctx, attempt)
			fail(t, k, client, ctx, attempt, pod)

			err := waited(t, done)
			if err == nil || !strings.HasSuffix(err.Error(), last) || len(err.Error()) > len(words) {
				t.Errorf("a failed attempt was waited on as %q; want it clipped, ending %q", err, last)
			}
			if got, _ := gathered(t, "abom_jobs_total", "pool", pool, "outcome", "failed"); got-failed != 1 {
				t.Errorf("failed Jobs rose by %v, want 1", got-failed)
			}
			for _, stage := range []string{"dispatch", "pending", "starting", "noticed"} {
				if n, _ := observedStage(t, pool, stage); n != 0 {
					t.Errorf("a failed Job's pod was read for its %s stage", stage)
				}
			}
		})
	}
}

// Stopping an attempt suspends its Job, which sends its pod SIGTERM and leaves the worker its grace
// period to report and sign what it did; waiting on it answers errStopped only once no pod is left,
// however the worker ended, since one told to stop has not finished what it was given.
func TestStoppingAnAttemptSuspendsItsJobAndWaitsForItsPodToGo(t *testing.T) {
	k, client, ctx := watchedPool(t, "watch-stopped-test")
	attempt := "3333dddd4444eeee5555ffff"
	pod := startWatched(t, k, client, ctx, attempt)
	if err := k.Stop(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	job, err := client.BatchV1().Jobs("abom").Get(ctx, k.name(attempt), metav1.GetOptions{})
	if err != nil || !suspended(job) {
		t.Fatalf("after stopping, the Job is %+v, %v; want it suspended", job.Spec.Suspend, err)
	}
	workerEnds(t, client, ctx, pod, 0, "")
	waittest.Until(t, "the watch to see the worker end", func() bool { ended, _ := k.workerEnded(attempt); return ended })

	waiting, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := k.Wait(waiting, attempt); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting while the stopped pod is still finishing answered %v", err)
	}
	if err := client.CoreV1().Pods("abom").Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := waited(t, waitFor(k, ctx, attempt)); !errors.Is(err, errStopped) {
		t.Errorf("waiting once the stopped pod is gone answered %v; want errStopped", err)
	}
}

// A watched attempt whose Job is gone is not waited on for ever: what the watch no longer holds is asked
// for, and a Job the API server has not got either fails the wait.
func TestAWatchedAttemptWhoseJobIsGoneFails(t *testing.T) {
	k, client, ctx := watchedPool(t, "watch-gone-test")
	attempt := "6666aaaa7777bbbb8888cccc"
	startWatched(t, k, client, ctx, attempt)

	done := waitFor(k, ctx, attempt)
	if err := client.BatchV1().Jobs("abom").Delete(ctx, k.name(attempt), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := waited(t, done); err == nil {
		t.Error("waiting on an attempt whose Job is gone answered as if it finished")
	}
}

// An attempt asked to stop is not finished by a worker that ends before the watch has seen its Job
// suspended: the watch can trail what this process itself asked for, and a session stopped part way
// would read as one that completed.
func TestAnAttemptAskedToStopIsNotFinishedBeforeTheWatchSeesItSuspended(t *testing.T) {
	k, client, ctx := watchedPool(t, "watch-trailing-test")
	attempt := "9999eeee8888dddd7777cccc"
	pod := startWatched(t, k, client, ctx, attempt)
	client.PrependReactor("patch", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	if err := k.Stop(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	waiting, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()

	done := waitFor(k, waiting, attempt)
	workerEnds(t, client, ctx, pod, 0, "")

	if err := waited(t, done); err == nil {
		t.Error("a worker asked to stop was waited on as finished before its Job was seen suspended")
	}
}

// A pool the API server will not let watch says so at once: the watch would otherwise retry quietly for
// ever, and the coordinator would never start.
func TestAPoolNotAllowedToWatchSaysSo(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("RBAC: no list"))
	})
	k := &Kubernetes{Client: client, Namespace: "abom", Image: "abom:dev", Pool: "watch-refused-test"}
	// Should the refusal go unheard, the watch gives up only with its context, and not as refused.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := k.Watch(ctx)

	if err == nil || !apierrors.IsForbidden(errors.Unwrap(err)) && !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("a pool forbidden to watch its pods started watching as %v", err)
	}
}

// A watch refused once it has started watches again once allowed: then a refusal is a token being
// rotated or a role being reapplied, and a watch stopped by one left every attempt waiting on Jobs and
// pods it would never see again, until each attempt's deadline.
func TestAWatchRefusedOnceItHasStartedWatchesAgainOnceAllowed(t *testing.T) {
	client := fake.NewSimpleClientset()
	jobsWatched := watchesRegistered(client, "jobs")
	first := kwatch.NewFakeWithChanSize(4, false)
	var watches, lists atomic.Int32
	var refusing, rewatched atomic.Bool
	client.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, kwatch.Interface, error) {
		if watches.Add(1) == 1 {
			return true, first, nil
		}
		// The fake sends a watch only what is written after it, where a server resumes from the list:
		// the attempt below starts once the watch that replaced the first is registered.
		w, err := client.Tracker().Watch(action.GetResource(), action.GetNamespace())
		rewatched.Store(err == nil)
		return true, w, err
	})
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		lists.Add(1)
		if refusing.Load() {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("RBAC: the role is being reapplied"))
		}
		return false, nil, nil
	})
	k := &Kubernetes{Client: client, Namespace: "abom", Image: "abom:dev", Pool: "watch-refused-later-test", Deadline: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := k.Watch(ctx); err != nil {
		t.Fatal(err)
	}

	refusing.Store(true)
	listed := lists.Load()
	first.Stop()
	waittest.Until(t, "the watch to list its pods again once its watch ended", func() bool { return lists.Load() != listed })
	refusing.Store(false)
	refused := lists.Load()
	waittest.Until(t, "the watch to list its pods again once allowed", func() bool { return lists.Load() != refused })
	waittest.Until(t, "the watch to watch its pods again once allowed", rewatched.Load)
	waittest.Until(t, "the watch to watch its Jobs", jobsWatched)
	attempt := "7777aaaa8888bbbb9999cccc"
	pod := startWatched(t, k, client, ctx, attempt)
	done := waitFor(k, ctx, attempt)
	workerEnds(t, client, ctx, pod, 0, "")
	if err := waited(t, done); err != nil {
		t.Errorf("an attempt started once the watch was allowed again was waited on as %v", err)
	}
}

// A launcher keeps nothing of an attempt once it is cleaned up, however it ended: a coordinator runs
// for months, and every session ever stopped would otherwise stay in its memory.
func TestACleanedUpAttemptLeavesNothingBehind(t *testing.T) {
	k, client, ctx := watchedPool(t, "watch-forget-test")
	attempt := "1212abab3434cdcd5656efef"
	startWatched(t, k, client, ctx, attempt)
	if err := k.Stop(ctx, attempt); err != nil {
		t.Fatal(err)
	}

	k.Cleanup(ctx, attempt)

	if _, kept := k.asked.Load(attempt); kept {
		t.Error("a cleaned-up attempt is still remembered as asked to stop")
	}
}

// A Job the watch still holds as it was made, suspended until its Secret existed, is no stopped
// attempt: Start resumed it, and the watch has not caught up. Taken for one, an attempt is abandoned as
// its worker starts.
func TestAJobTheWatchStillHoldsAsMadeIsNotAStoppedAttempt(t *testing.T) {
	client := fake.NewSimpleClientset()
	podsWatched := watchesRegistered(client, "pods")
	jobs := kwatch.NewFakeWithChanSize(4, false)
	client.PrependWatchReactor("jobs", func(k8stesting.Action) (bool, kwatch.Interface, error) { return true, jobs, nil })
	k := &Kubernetes{Client: client, Namespace: "abom", Image: "abom:dev", Pool: "watch-made-test", Deadline: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := k.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	waittest.Until(t, "the watch to watch the pool's pods", podsWatched)
	attempt := "4444aaaa5555bbbb6666cccc"
	if err := k.Start(ctx, Launch{Attempt: attempt, Grant: authz.Envelope{PayloadType: authz.PayloadType}}); err != nil {
		t.Fatal(err)
	}
	started, err := client.BatchV1().Jobs("abom").Get(ctx, k.name(attempt), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	made, suspended := started.DeepCopy(), true
	made.Spec.Suspend = &suspended
	jobs.Add(made)
	waittest.Until(t, "the watch to hold the Job as made", func() bool {
		_, err := k.watch.jobs.Jobs("abom").Get(made.Name)
		return err == nil
	})

	done := waitFor(k, ctx, attempt)
	workerEnds(t, client, ctx, attemptPod(t, k, client, ctx, attempt, corev1.PodStatus{}), 0, "")

	if err := waited(t, done); err != nil {
		t.Errorf("an attempt whose Job the watch held as made was waited on as %v; want its worker's end", err)
	}
}

// podStops has the pod finish, as its attestor stopping lets it.
func podStops(t *testing.T, client *fake.Clientset, ctx context.Context, name string) {
	t.Helper()
	pod, err := client.CoreV1().Pods("abom").Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodSucceeded
	if _, err := client.CoreV1().Pods("abom").UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func secretExists(t *testing.T, client *fake.Clientset, ctx context.Context, name string) bool {
	t.Helper()
	_, err := client.CoreV1().Secrets("abom").Get(ctx, name, metav1.GetOptions{})
	return err == nil
}

// An attempt noticed as its worker ended keeps its Secret until its pod has stopped: the kubelet mounts
// it until then, and warns of every attempt whose Secret went sooner.
func TestAWatchedAttemptKeepsItsSecretUntilItsPodStops(t *testing.T) {
	k, client, ctx := watchedPool(t, "watch-secret-test")
	attempt := "7777aaaa8888bbbb9999cccc"
	pod := startWatched(t, k, client, ctx, attempt)
	done := waitFor(k, ctx, attempt)
	workerEnds(t, client, ctx, pod, 0, "")
	if err := waited(t, done); err != nil {
		t.Fatal(err)
	}

	k.Cleanup(ctx, attempt)

	if !secretExists(t, client, ctx, k.name(attempt)) {
		t.Fatal("the Secret went while the attempt's pod was still stopping")
	}
	podStops(t, client, ctx, pod.Name)
	waittest.Until(t, "the Secret to go once the attempt's pod stopped", func() bool {
		return !secretExists(t, client, ctx, k.name(attempt))
	})
}

// An attempt abandoned while its worker still runs is stopped at once: its Job and Secret go
// with nothing waited for.
func TestAWatchedAttemptAbandonedWhileItsWorkerRunsGoesAtOnce(t *testing.T) {
	k, client, ctx := watchedPool(t, "watch-abandon-test")
	attempt := "aaaa7777bbbb8888cccc9999"
	startWatched(t, k, client, ctx, attempt)

	k.Cleanup(ctx, attempt)

	if secretExists(t, client, ctx, k.name(attempt)) {
		t.Error("an attempt abandoned while its worker ran kept its Secret")
	}
	if _, err := client.BatchV1().Jobs("abom").Get(ctx, k.name(attempt), metav1.GetOptions{}); err == nil {
		t.Error("an attempt abandoned while its worker ran kept its Job")
	}
}
