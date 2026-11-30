package execution

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	batchlisters "k8s.io/client-go/listers/batch/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// attemptLabel names the attempt a Job and its pod belong to.
const attemptLabel = "abom.github.com/attempt"

// watchRecheck is how often a watched attempt is read again with nothing having changed.
const watchRecheck = 30 * time.Second

// podStopGrace bounds how long an attempt whose worker ended is kept for its pod to stop: past
// the pod's own grace period, whatever holds it is not the attestor stopping.
const podStopGrace = 2 * time.Minute

// watch is what the pool's watch of its Jobs and pods holds, and who is waiting on which attempt.
type watch struct {
	jobs batchlisters.JobLister
	pods corelisters.PodLister
	// stop ends the watch, which otherwise lasts as long as the context it was started with.
	stop context.CancelFunc

	mu      sync.Mutex
	waiting map[string]chan struct{}
}

// Watch has the pool's Jobs and pods watched rather than asked for, which Wait and Cleanup need: they
// read them as the watch last saw them and wake when either changes.
func (k *Kubernetes) Watch(ctx context.Context) error {
	selector := labels.SelectorFromSet(k.poolLabels()).String()
	factory := informers.NewSharedInformerFactoryWithOptions(k.Client, 0, informers.WithNamespace(k.Namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = selector }))
	w := &watch{jobs: factory.Batch().V1().Jobs().Lister(), pods: factory.Core().V1().Pods().Lister(),
		waiting: map[string]chan struct{}{}}
	handler := cache.ResourceEventHandlerFuncs{AddFunc: w.changed, DeleteFunc: w.changed,
		UpdateFunc: func(_, now any) { w.changed(now) }}
	watching, stop := context.WithCancel(ctx)
	refused := make(chan error, 1)
	for _, informer := range []cache.SharedIndexInformer{factory.Batch().V1().Jobs().Informer(),
		factory.Core().V1().Pods().Informer()} {
		if _, err := informer.AddEventHandler(handler); err != nil {
			stop()
			return err
		}
		// Every refusal is retried: once the watch has started it is a token being rotated or a role being
		// reapplied, and a watch stopped by one would never see an attempt end again.
		if err := informer.SetWatchErrorHandlerWithContext(func(ctx context.Context, r *cache.Reflector, err error) {
			cache.DefaultWatchErrorHandler(ctx, r, err)
			if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
				select {
				case refused <- err:
				default:
				}
			}
		}); err != nil {
			stop()
			return err
		}
	}
	factory.Start(watching.Done())
	synced := make(chan map[reflect.Type]bool, 1)
	go func() { synced <- factory.WaitForCacheSync(watching.Done()) }()
	// Refused before it has started, the watch would retry quietly and hold the coordinator's start for ever.
	select {
	case err := <-refused:
		stop()
		factory.Shutdown()
		return fmt.Errorf("watching the %s pool's Jobs and pods: %w", k.Pool, err)
	case all := <-synced:
		for kind, ok := range all {
			if !ok {
				stop()
				factory.Shutdown()
				return fmt.Errorf("watching the %s pool's %v: %w", k.Pool, kind, ctx.Err())
			}
		}
	}
	w.stop = stop
	k.watch = w
	return nil
}

// changed wakes whoever waits on the attempt obj belongs to.
func (w *watch) changed(obj any) {
	if gone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = gone.Obj
	}
	m, err := meta.Accessor(obj)
	if err != nil {
		return
	}
	w.mu.Lock()
	wake := w.waiting[m.GetLabels()[attemptLabel]]
	w.mu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// await answers what wakes on attempt's changes, and how to stop waiting.
func (w *watch) await(attempt string) (<-chan struct{}, func()) {
	wake := make(chan struct{}, 1)
	w.mu.Lock()
	w.waiting[attempt] = wake
	w.mu.Unlock()
	return wake, func() {
		w.mu.Lock()
		delete(w.waiting, attempt)
		w.mu.Unlock()
	}
}

// readJob is the attempt's Job as the watch last saw it, or as the API server has it where the watch
// has not seen it yet.
func (k *Kubernetes) readJob(ctx context.Context, name string) (*batchv1.Job, error) {
	if job, err := k.watch.jobs.Jobs(k.Namespace).Get(name); err == nil {
		return job, nil
	}
	return k.Client.BatchV1().Jobs(k.Namespace).Get(ctx, name, metav1.GetOptions{})
}

// attemptPods are the attempt's pods, as the watch last saw them; a pool not watched has seen none.
func (k *Kubernetes) attemptPods(attempt string) []*corev1.Pod {
	if k.watch == nil {
		return nil
	}
	pods, _ := k.watch.pods.Pods(k.Namespace).List(labels.SelectorFromSet(labels.Set{attemptLabel: attempt}))
	return pods
}
