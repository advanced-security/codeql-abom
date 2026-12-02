// Package agentnet is how an authoring session's agent reaches Copilot from a cluster: through one ready
// listener of the egress proxy, pinned for the session's life, whose authorities this server verified as
// signed by the listener's own SPIFFE identity. The listener reads api.github.com with those authorities,
// so they are all the agent is told to trust beside its image's roots.
package agentnet

import (
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	discoverylisters "k8s.io/client-go/listers/discovery/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/advanced-security/codeql-abom/internal/execution"
)

// Listeners are the authoring pool's listeners of the egress proxy, as their Service's EndpointSlices name
// them. Each ready one's authorities are read from it and verified as it appears, and again only as they
// would have rotated; each session is pinned to the ready one, with verified authorities, holding the
// fewest sessions.
type Listeners struct {
	Client    kubernetes.Interface
	Namespace string
	// Service is the listeners' Service.
	Service string
	// Port and Publishing are the names of a listener's proxy port, and of the port it publishes its
	// authorities on.
	Port, Publishing string
	// Identity is the SPIFFE ID every listener signs as, verified against Roots.
	Identity string
	Roots    *x509.CertPool
	// Hosts are what the listeners read, and all an authority of theirs may sign.
	Hosts []string
	// Log says what was verified or refused, and what went away.
	Log io.Writer
	// Fetch reads what the listener at url publishes; nil reads it over HTTP.
	Fetch func(ctx context.Context, url string) ([]byte, error)
	// Now is the clock; nil is the wall clock.
	Now func() time.Time

	mu        sync.Mutex
	listeners map[string]*listener
	// unwatched is why the listeners cannot be watched, nil while they are or before Watch.
	unwatched error
	// watchAuth is set when a watch of the listeners, rather than the list, was refused. authFailed
	// carries that to Watch, which must not stop a watch it is still retrying.
	watchAuth  bool
	authFailed chan error
	// settling lets one pass at a time read what the listeners publish, outside mu.
	settling sync.Mutex
}

// listener is one pod of the listeners' Service.
type listener struct {
	key, name, address string
	proxy, publishing  int32
	ready              bool
	// bundle is what verified, while it may be handed to a session; given is the last that was, which
	// what it publishes next must go on from.
	bundle, given *Bundle
	refused       error
	// again is when a listener refused is read again.
	again time.Time
	// generation advances when the listener goes unready, so a read started before that is discarded:
	// it may have restarted, and be holding other authorities, by the time the read answers.
	generation uint64
	// live are the sessions pinned to it now.
	live int
	// gone closes once it is removed from the Service or terminating.
	gone chan struct{}
}

// refusedAgain is how long a listener whose authorities were refused waits to be read again: a listener
// still starting has no identity yet.
const refusedAgain = 30 * time.Second

// readLimit bounds a publication, which holds two certificates and a chain.
const readLimit = 1 << 20

func (l *Listeners) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *Listeners) say(format string, a ...any) {
	if l.Log != nil {
		fmt.Fprintf(l.Log, "serve: "+format+"\n", a...)
	}
}

// Watch follows the listeners' EndpointSlices until ctx ends, reading each ready listener's authorities
// as it appears and again as they rotate. It answers once the endpoints are first read, or why they
// cannot be: every session is then refused, saying so. A list having synced is not a watch. A watch the
// API server refuses is recorded, and retried: a token rotating or a role being reapplied clears when
// the watch is opened.
func (l *Listeners) Watch(ctx context.Context) error {
	selector := labels.SelectorFromSet(labels.Set{discoveryv1.LabelServiceName: l.Service}).String()
	authFailed := make(chan error, 1)
	l.mu.Lock()
	l.authFailed = authFailed
	l.watchAuth = false
	l.mu.Unlock()
	informer := cache.NewSharedIndexInformer(&cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
			opts.LabelSelector = selector
			return l.Client.DiscoveryV1().EndpointSlices(l.Namespace).List(ctx, opts)
		},
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			opts.LabelSelector = selector
			w, err := l.Client.DiscoveryV1().EndpointSlices(l.Namespace).Watch(ctx, opts)
			l.noteWatch(err)
			return w, err
		},
	}, &discoveryv1.EndpointSlice{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	changed := make(chan struct{}, 1)
	wake := func(any) {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: wake, DeleteFunc: wake,
		UpdateFunc: func(was, now any) {
			l.changed(was, now)
			wake(now)
		}}); err != nil {
		return l.refuse(err)
	}
	if err := informer.SetWatchErrorHandlerWithContext(func(ctx context.Context, r *cache.Reflector, err error) {
		cache.DefaultWatchErrorHandler(ctx, r, err)
		if !apierrors.IsForbidden(err) && !apierrors.IsUnauthorized(err) {
			return
		}
		// A watch the client refused was recorded as it was opened. What remains is a list refused,
		// which Watch returns, or a watch that dropped after it had opened, which is retried.
		l.mu.Lock()
		opened := l.watchAuth
		if !opened {
			l.unwatched = fmt.Errorf("watching the EndpointSlices of %s: %w", l.Service, err)
		}
		l.mu.Unlock()
		select {
		case authFailed <- err:
		default:
		}
	}); err != nil {
		return l.refuse(err)
	}
	watching, stop := context.WithCancel(ctx)
	go informer.Run(watching.Done())
	synced := make(chan bool, 1)
	go func() { synced <- cache.WaitForCacheSync(watching.Done(), informer.HasSynced) }()
	select {
	case err := <-authFailed:
		l.mu.Lock()
		fromWatch := l.watchAuth
		l.mu.Unlock()
		// A list the API server refuses never syncs, and there is nothing to retry into. A watch it
		// refuses can follow a list that did: that one is retried, and sessions stay refused until it opens.
		if fromWatch || informer.HasSynced() {
			select {
			case ok := <-synced:
				if !ok {
					stop()
					return l.refuse(err)
				}
			case <-ctx.Done():
				stop()
				return l.refuse(ctx.Err())
			}
			break
		}
		stop()
		return l.refuse(err)
	case ok := <-synced:
		if !ok {
			stop()
			l.mu.Lock()
			err := l.unwatched
			l.mu.Unlock()
			if err != nil {
				return err
			}
			return l.refuse(ctx.Err())
		}
	}
	go l.follow(watching, stop, discoverylisters.NewEndpointSliceLister(informer.GetIndexer()), changed)
	return nil
}

// noteWatch records a watch of the listeners opening or being refused. A refusal is kept until a later
// watch opens, so sessions are not pinned from a list the coordinator can no longer see change.
func (l *Listeners) noteWatch(err error) {
	if err == nil {
		l.mu.Lock()
		l.unwatched = nil
		l.watchAuth = false
		l.mu.Unlock()
		return
	}
	if !apierrors.IsForbidden(err) && !apierrors.IsUnauthorized(err) {
		return
	}
	wrapped := fmt.Errorf("watching the EndpointSlices of %s: %w", l.Service, err)
	l.mu.Lock()
	l.unwatched = wrapped
	l.watchAuth = true
	ch := l.authFailed
	l.mu.Unlock()
	if ch != nil {
		select {
		case ch <- wrapped:
		default:
		}
	}
}

// refuse records why the listeners cannot be watched, and answers it.
func (l *Listeners) refuse(err error) error {
	err = fmt.Errorf("watching the EndpointSlices of %s: %w", l.Service, err)
	l.mu.Lock()
	l.unwatched = err
	l.mu.Unlock()
	return err
}

// follow reads the listeners again whenever their endpoints change, and whenever what one published is
// due to be read again, until ctx ends.
func (l *Listeners) follow(ctx context.Context, stop context.CancelFunc, lister discoverylisters.EndpointSliceLister,
	changed <-chan struct{}) {
	defer stop()
	selector := labels.SelectorFromSet(labels.Set{discoveryv1.LabelServiceName: l.Service})
	for {
		found, err := lister.EndpointSlices(l.Namespace).List(selector)
		if err == nil {
			l.observe(found)
		}
		l.settle(ctx)
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-time.After(l.due()):
		}
	}
}

// due is how long until what a listener published is next to be read again, a minute at most.
func (l *Listeners) due() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now, wait := l.now(), time.Minute
	for _, e := range l.listeners {
		next := e.again
		if e.bundle != nil {
			next = e.bundle.until
		}
		if !e.ready || next.IsZero() {
			continue
		}
		wait = min(wait, max(next.Sub(now), time.Second))
	}
	return wait
}

// changed reads one update of a slice of the Service as it came, since the endpoints read afterwards may
// already be ready again: a listener that was ready and is not may have restarted, with new authorities,
// so what it publishes is read again once it is ready.
func (l *Listeners) changed(was, now any) {
	before, ok := was.(*discoveryv1.EndpointSlice)
	after, also := now.(*discoveryv1.EndpointSlice)
	if !ok || !also {
		return
	}
	still := map[string]bool{}
	for _, e := range after.Endpoints {
		key, _ := endpointKey(e)
		still[key] = ready(e)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range before.Endpoints {
		key, _ := endpointKey(e)
		if found := l.listeners[key]; found != nil && ready(e) && !still[key] {
			found.bundle, found.refused = nil, nil
			found.generation++
		}
	}
}

// endpointKey is how an endpoint is known: its pod's UID, or its address; and its name, its pod's.
func endpointKey(e discoveryv1.Endpoint) (key, name string) {
	if len(e.Addresses) > 0 {
		key, name = e.Addresses[0], e.Addresses[0]
	}
	if r := e.TargetRef; r != nil {
		key, name = cmp.Or(string(r.UID), key), cmp.Or(r.Name, name)
	}
	return key, name
}

// ready reports whether an endpoint is ready, as a condition never set is.
func ready(e discoveryv1.Endpoint) bool { return e.Conditions.Ready == nil || *e.Conditions.Ready }

// observe takes found as the Service's endpoints: a listener removed or terminating is gone, and what was
// pinned to it learns so; one only not ready stays, taking no more sessions.
func (l *Listeners) observe(endpointSlices []*discoveryv1.EndpointSlice) {
	seen := map[string]*listener{}
	for _, s := range endpointSlices {
		if s.Labels[discoveryv1.LabelServiceName] != l.Service || s.AddressType == discoveryv1.AddressTypeFQDN {
			continue
		}
		proxy, publishing := port(s, l.Port), port(s, l.Publishing)
		for _, e := range s.Endpoints {
			if len(e.Addresses) == 0 || e.Conditions.Terminating != nil && *e.Conditions.Terminating {
				continue
			}
			key, name := endpointKey(e)
			seen[key] = &listener{key: key, name: name, address: e.Addresses[0], proxy: proxy, publishing: publishing,
				ready: ready(e) && proxy != 0 && publishing != 0}
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.listeners == nil {
		l.listeners = map[string]*listener{}
	}
	for key, e := range l.listeners {
		if _, ok := seen[key]; !ok {
			close(e.gone)
			delete(l.listeners, key)
			l.say("the egress listener %s at %s went away, and with it the authorities %d sessions pinned to it trusted",
				e.name, e.address, e.live)
		}
	}
	for key, found := range seen {
		if e, ok := l.listeners[key]; ok {
			if e.ready && !found.ready {
				e.bundle, e.refused = nil, nil
				e.generation++
			}
			e.ready, e.proxy, e.publishing = found.ready, found.proxy, found.publishing
			continue
		}
		found.gone = make(chan struct{})
		l.listeners[key] = found
	}
}

// port is the number of the port a slice names name, or 0 where it names none.
func port(s *discoveryv1.EndpointSlice, name string) int32 {
	for _, p := range s.Ports {
		if p.Name != nil && *p.Name == name && p.Port != nil {
			return *p.Port
		}
	}
	return 0
}

// settle reads what each ready listener publishes where it was never read, where what was read would
// have rotated, or where a refusal is due to be tried again. A pair whose rotation has passed, published
// by a listener whose clock is behind, is read again every time: a session handed it as the listener
// rotates would trust its listener for less than a period.
func (l *Listeners) settle(ctx context.Context) {
	l.settling.Lock()
	defer l.settling.Unlock()
	type due struct {
		key, name, address, url string
		generation              uint64
	}
	var reading []due
	l.mu.Lock()
	now := l.now()
	for key, e := range l.listeners {
		fresh := e.bundle != nil && now.Before(e.bundle.until) && e.bundle.Rotates.After(now)
		waiting := e.refused != nil && now.Before(e.again)
		if e.ready && !fresh && !waiting {
			reading = append(reading, due{key, e.name, e.address,
				"http://" + net.JoinHostPort(e.address, fmt.Sprint(e.publishing)) + "/authority", e.generation})
		}
	}
	l.mu.Unlock()
	slices.SortFunc(reading, func(a, b due) int { return strings.Compare(a.address, b.address) })
	for _, d := range reading {
		bundle, err := l.read(ctx, d.url)
		l.mu.Lock()
		if e := l.listeners[d.key]; e != nil && e.generation == d.generation {
			l.verified(e, bundle, err)
		}
		l.mu.Unlock()
	}
}

// read reads and verifies what the listener at url publishes.
func (l *Listeners) read(ctx context.Context, url string) (Bundle, error) {
	fetch := l.Fetch
	if fetch == nil {
		fetch = fetchHTTP
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	body, err := fetch(ctx, url)
	if err != nil {
		return Bundle{}, err
	}
	return Verify(body, l.Roots, l.Identity, l.Hosts, l.now())
}

// verified keeps what reading e answered, saying so when it changes; called holding mu.
func (l *Listeners) verified(e *listener, bundle Bundle, err error) {
	if err != nil {
		if e.refused == nil || e.refused.Error() != err.Error() {
			l.say("refused the authorities the egress listener %s at %s publishes: %v", e.name, e.address, err)
		}
		e.bundle, e.refused, e.again = nil, err, l.now().Add(refusedAgain)
		return
	}
	if e.given != nil && !bundle.follows(*e.given) {
		l.say("the egress listener %s at %s restarted: its authorities are not those it published before, so the "+
			"%d sessions pinned to it end", e.name, e.address, e.live)
		close(e.gone)
		e.gone = make(chan struct{})
	}
	if e.given == nil || !e.given.Rotates.Equal(bundle.Rotates) || !bundle.follows(*e.given) {
		l.say("verified the authorities the egress listener %s at %s publishes for %s, signed as %s; they rotate at %s",
			e.name, e.address, strings.Join(l.Hosts, ", "), l.Identity, bundle.Rotates.UTC().Format(time.RFC3339))
	}
	e.bundle, e.given, e.refused = &bundle, &bundle, nil
}

// reads reads what listeners publish, never through a proxy, and keeps no connection open between reads:
// they come once a period, or every half minute while a listener is refused.
var reads = &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}

// fetchHTTP reads what a listener publishes at url.
func fetchHTTP(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := reads.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, readLimit))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		said, _, _ := strings.Cut(strings.TrimSpace(string(body)), "\n")
		return nil, fmt.Errorf("%s answered %d: %s", req.URL.Host, resp.StatusCode, said)
	}
	return body, nil
}

// Refusal is why no session can reach Copilot now, in words, nil while a ready listener's authorities
// are verified.
func (l *Listeners) Refusal() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.refusal()
}

// refusal is Refusal, called holding mu.
func (l *Listeners) refusal() error {
	const none = "no session can reach Copilot: "
	if l.unwatched != nil {
		return fmt.Errorf(none+"the listeners of the egress proxy for authoring sessions cannot be watched: %w", l.unwatched)
	}
	var reasons []string
	unread := false
	for _, key := range slices.Sorted(maps.Keys(l.listeners)) {
		switch e := l.listeners[key]; {
		case !e.ready:
		case e.bundle != nil:
			return nil
		case e.refused != nil:
			reasons = append(reasons, e.address+": "+e.refused.Error())
		default:
			unread = true
		}
	}
	switch {
	case len(reasons) > 0:
		return errors.New(none + "no listener of the egress proxy for authoring sessions publishes authorities this " +
			"server trusts; " + strings.Join(reasons, "; "))
	case unread:
		return errors.New(none + "the authorities of the egress proxy's listeners for authoring sessions are not read yet")
	}
	return errors.New(none + "no listener of the egress proxy for authoring sessions is ready")
}

// Pin pins a session to the ready listener with verified authorities that holds the fewest sessions,
// answering where the session's pod reaches out and what its agent trusts there, what closes once that
// listener goes away, and what lets the session go once it has ended.
func (l *Listeners) Pin(ctx context.Context) (execution.Egress, <-chan struct{}, func(), error) {
	l.settle(ctx)
	l.mu.Lock()
	defer l.mu.Unlock()
	// Not even a listener verified a moment ago, while this server cannot watch them: it would not see
	// one restart or go away.
	if l.unwatched != nil {
		return execution.Egress{}, nil, nil, l.refusal()
	}
	var chosen *listener
	for _, key := range slices.Sorted(maps.Keys(l.listeners)) {
		e := l.listeners[key]
		if !e.ready || e.bundle == nil {
			continue
		}
		if chosen == nil || e.live < chosen.live || e.live == chosen.live && e.address < chosen.address {
			chosen = e
		}
	}
	if chosen == nil {
		return execution.Egress{}, nil, nil, l.refusal()
	}
	chosen.live++
	release := sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		chosen.live--
	})
	pin := execution.Egress{Proxy: "http://" + net.JoinHostPort(chosen.address, fmt.Sprint(chosen.proxy)),
		Authorities: slices.Clone(chosen.bundle.PEM)}
	return pin, chosen.gone, release, nil
}
