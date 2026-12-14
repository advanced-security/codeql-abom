package agentnet

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kwatch "k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/advanced-security/codeql-abom/internal/egress"
	"github.com/advanced-security/codeql-abom/internal/execution"
	"github.com/advanced-security/codeql-abom/internal/spiffetest"
	"github.com/advanced-security/codeql-abom/internal/waittest"
)

const (
	listenerID = "spiffe://cluster.local/ns/abom/sa/abom-egress-proxy"
	service    = "abom-egress-proxy"
)

var hosts = []string{"api.github.com"}

// clock is a time a test moves by hand, which the listeners and the coordinator both read.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) move(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// replica is one listener of the authoring pool as a test runs it: its authorities on the test's clock,
// published as the identity mounted in its directory, and how often they were read.
type replica struct {
	authorities *egress.Authorities
	publish     http.Handler
	dir         string
	read        int
}

// bench is a coordinator's Listeners whose reads reach the test's replicas, by address, rather than a
// network.
type bench struct {
	ca       *spiffetest.CA
	clock    *clock
	net      *Listeners
	log      *bytes.Buffer
	mu       sync.Mutex
	replicas map[string]*replica
	urls     []string
}

func newBench(t *testing.T) *bench {
	t.Helper()
	b := &bench{ca: spiffetest.NewCA(t), clock: &clock{at: time.Now().Truncate(time.Second)},
		log: &bytes.Buffer{}, replicas: map[string]*replica{}}
	b.net = &Listeners{Namespace: "abom", Service: service, Port: "authoring", Publishing: "authoring-m",
		Identity: listenerID, Roots: b.ca.Pool(), Hosts: hosts, Log: b.log, Now: b.clock.now, Fetch: b.fetch}
	return b
}

// replica starts a listener at address, its identity mounted as id; an empty id mounts none.
func (b *bench) replica(t *testing.T, address, id string) *replica {
	t.Helper()
	return b.lagging(t, address, id, 0)
}

// lagging starts a listener at address, as replica does, whose clock reads lag behind the test's.
func (b *bench) lagging(t *testing.T, address, id string, lag time.Duration) *replica {
	t.Helper()
	a, err := egress.NewAuthorities(hosts, egress.RotationPeriod, func() time.Time { return b.clock.now().Add(-lag) })
	if err != nil {
		t.Fatal(err)
	}
	r := &replica{authorities: a, dir: t.TempDir()}
	if id != "" {
		b.mount(t, r, id)
	}
	dir := r.dir
	r.publish = a.Publish(func() (egress.Identity, error) {
		id, err := execution.LoadSVID(dir)
		if err != nil {
			return nil, err
		}
		return id, nil
	})
	b.mu.Lock()
	b.replicas[address] = r
	b.mu.Unlock()
	return r
}

// mount mounts an identity naming id for r, valid for as long as the test's clock runs.
func (b *bench) mount(t *testing.T, r *replica, id string) {
	t.Helper()
	b.ca.MountLasting(t, r.dir, id, 2*egress.AuthorityLifetime)
}

// fetch answers what the replica at the URL's address publishes there.
func (b *bench) fetch(_ context.Context, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.urls = append(b.urls, raw)
	r := b.replicas[u.Hostname()]
	if r != nil {
		r.read++
	}
	b.mu.Unlock()
	if r == nil {
		return nil, fmt.Errorf("nothing listens at %s", u.Host)
	}
	rec := httptest.NewRecorder()
	r.publish.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, raw, nil))
	if rec.Code != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d: %s", u.Host, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	return rec.Body.Bytes(), nil
}

func (b *bench) reads(address string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.replicas[address].read
}

// pair is what a replica publishes as current and next, as one bundle.
func (r *replica) pair(t *testing.T) []byte {
	t.Helper()
	current, next, _, err := r.authorities.Pair()
	if err != nil {
		t.Fatal(err)
	}
	return append(current, next...)
}

// endpoint is one listener as an EndpointSlice names it.
type endpoint struct {
	address            string
	ready, terminating bool
}

// slice is an EndpointSlice of the listeners' Service, or another, naming endpoints on the pool's ports.
func slice(name, of string, endpoints ...endpoint) *discoveryv1.EndpointSlice {
	s := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "abom",
		Labels: map[string]string{discoveryv1.LabelServiceName: of}}, AddressType: discoveryv1.AddressTypeIPv4}
	for _, p := range []struct {
		name string
		port int32
	}{{"discovery", 3129}, {"authoring", 3128}, {"authoring-m", 4128}} {
		s.Ports = append(s.Ports, discoveryv1.EndpointPort{Name: &p.name, Port: &p.port})
	}
	for _, e := range endpoints {
		ready, terminating := e.ready, e.terminating
		s.Endpoints = append(s.Endpoints, discoveryv1.Endpoint{Addresses: []string{e.address},
			Conditions: discoveryv1.EndpointConditions{Ready: &ready, Terminating: &terminating},
			TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "abom-egress-proxy-" + e.address,
				UID: types.UID("pod-" + e.address)}})
	}
	return s
}

// pinned pins a session, failing the test if none can be.
func pinned(t *testing.T, l *Listeners) (execution.Egress, <-chan struct{}, func()) {
	t.Helper()
	pin, gone, release, err := l.Pin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return pin, gone, release
}

// identity is an SVID naming id issued by ca, as a signer.
func identity(t *testing.T, ca *spiffetest.CA, id string) *execution.Identity {
	t.Helper()
	svid, err := execution.LoadSVID(ca.Mount(t, id))
	if err != nil {
		t.Fatal(err)
	}
	return svid
}

// everyIPv4 is every IPv4 address, as a range.
var everyIPv4 = &net.IPNet{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 32)}

// madeAuthority is a certificate authority as a listener makes one at now, for hosts, shaped by shape before
// it is signed, as PEM.
func madeAuthority(t *testing.T, now time.Time, shape func(*x509.Certificate)) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "authority"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(-time.Minute).Add(egress.AuthorityLifetime),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
		PermittedDNSDomainsCritical: true, PermittedDNSDomains: hosts,
		ExcludedDNSDomains: egress.SubdomainsOf(hosts),
		ExcludedIPRanges:   []*net.IPNet{everyIPv4, {IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}}}
	if shape != nil {
		shape(template)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// published is body signed as id over message's bytes, as a listener serves it.
func published(t *testing.T, id *execution.Identity, body egress.Published, message func([]byte) []byte) []byte {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := id.Sign(context.Background(), message(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(egress.Publication{Body: b, Signature: sig, Chain: id.ChainPEM()})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The coordinator trusts a listener's authorities only as that listener published them: signed by its
// own identity, chained to the roots every worker's identity chains to, over a digest no other statement
// shares, and each authority a certificate authority that may sign only the hosts the listener reads,
// nothing but certificates and no other authority, for no more than a day, valid now and through the
// period a session given it would trust it. Anything else is refused, naming what was wrong. The
// listener's clock may be a minute from this server's either way, which lengthens no authority's life.
func TestAListenersAuthoritiesAreTrustedOnlyAsItsOwnIdentitySignedThem(t *testing.T) {
	ca, now := spiffetest.NewCA(t), time.Now()
	own := identity(t, ca, listenerID)
	good := egress.Published{Hosts: hosts, Current: madeAuthority(t, now, nil), Next: madeAuthority(t, now, nil),
		Rotates: now.Add(time.Hour)}
	with := func(change func(*egress.Published)) egress.Published {
		p := good
		change(&p)
		return p
	}
	shaped := func(shape func(*x509.Certificate)) func(*egress.Published) {
		return func(p *egress.Published) { p.Next = madeAuthority(t, now, shape) }
	}
	// Another authority swapped in after the listener signed.
	var tampered egress.Publication
	if err := json.Unmarshal(published(t, own, good, egress.PublicationMessage), &tampered); err != nil {
		t.Fatal(err)
	}
	swapped := good
	swapped.Next = madeAuthority(t, now, nil)
	tampered.Body, _ = json.Marshal(swapped)
	altered, _ := json.Marshal(tampered)
	for name, c := range map[string]struct {
		publication []byte
		refused     string
	}{
		"what the listener signed": {publication: published(t, own, good, egress.PublicationMessage)},
		"signed as another identity": {published(t, identity(t, ca, "spiffe://cluster.local/ns/abom/sa/abom-worker-authoring"),
			good, egress.PublicationMessage), "signed as spiffe://cluster.local/ns/abom/sa/abom-worker-authoring, not " + listenerID},
		"signed under another trust's roots": {published(t, identity(t, spiffetest.NewCA(t), listenerID), good,
			egress.PublicationMessage), "does not chain to a trusted root"},
		"altered after it was signed":         {altered, "signature"},
		"signed over its body's digest alone": {published(t, own, good, func(b []byte) []byte { return b }), "signature"},
		"not a publication":                   {[]byte("<html>"), "not a publication"},
		"an authority that is not one": {published(t, own, with(func(p *egress.Published) {
			p.Current = madeAuthority(t, now, func(c *x509.Certificate) { c.IsCA, c.MaxPathLenZero = false, false })
		}), egress.PublicationMessage), "its current authority is not a certificate authority"},
		"an authority for another host too": {published(t, own, with(shaped(func(c *x509.Certificate) {
			c.PermittedDNSDomains = []string{"api.github.com", "github.com"}
		})), egress.PublicationMessage), "its next authority may sign api.github.com and github.com, not exactly api.github.com"},
		"constraints not held critical": {published(t, own, with(shaped(func(c *x509.Certificate) {
			c.PermittedDNSDomainsCritical = false
		})), egress.PublicationMessage), "its next authority does not hold its names critical"},
		"an authority that may sign for any address": {published(t, own, with(shaped(func(c *x509.Certificate) {
			c.ExcludedIPRanges = nil
		})), egress.PublicationMessage), "its next authority may sign for an IP address"},
		"an authority that may sign for the host's subdomains": {published(t, own, with(shaped(func(c *x509.Certificate) {
			c.ExcludedDNSDomains = nil
		})), egress.PublicationMessage), "its next authority may sign for a subdomain of its host"},
		"an authority that may sign for an IPv6 address": {published(t, own, with(func(p *egress.Published) {
			p.Current = madeAuthority(t, now, func(c *x509.Certificate) { c.ExcludedIPRanges = []*net.IPNet{everyIPv4} })
		}), egress.PublicationMessage), "its current authority may sign for an IP address"},
		"an authority that may sign authorities": {published(t, own, with(shaped(func(c *x509.Certificate) {
			c.MaxPathLen, c.MaxPathLenZero = 1, false
		})), egress.PublicationMessage), "its next authority may sign other authorities"},
		"an authority that does more than sign": {published(t, own, with(shaped(func(c *x509.Certificate) {
			c.KeyUsage |= x509.KeyUsageDigitalSignature
		})), egress.PublicationMessage), "its next authority may do more than sign certificates"},
		"an authority that lives two days": {published(t, own, with(shaped(func(c *x509.Certificate) {
			c.NotAfter = c.NotBefore.Add(48 * time.Hour)
		})), egress.PublicationMessage), "its next authority lives 48h0m0s, more than 24h0m0s"},
		"an authority that has expired": {published(t, own, with(func(p *egress.Published) {
			p.Current = madeAuthority(t, now.Add(-25*time.Hour), nil)
		}), egress.PublicationMessage), "its current authority is not valid now"},
		"a next authority that ends inside its period": {published(t, own, with(shaped(func(c *x509.Certificate) {
			c.NotAfter = now.Add(2 * time.Hour)
		})), egress.PublicationMessage), "its next authority ends"},
		// A listener's clock may be a minute from this server's either way, and no more; an authority's
		// end is not moved by it.
		"a rotation a moment past, as a listener whose clock is behind publishes it": {publication: published(t, own,
			with(func(p *egress.Published) { p.Rotates = now.Add(-50 * time.Millisecond) }), egress.PublicationMessage)},
		"a rotation that passed two minutes ago": {published(t, own, with(func(p *egress.Published) {
			p.Rotates = now.Add(-2 * time.Minute)
		}), egress.PublicationMessage), "rotated"},
		// An authority is made a minute before its listener's clock says, so the certificate the agent is
		// handed is valid by its own clock only where the listener runs less than a minute ahead of it.
		// The current authority signs from now; the next from the rotation, which is all it need be valid by.
		"a current authority made by a listener whose clock is half a minute ahead": {publication: published(t, own,
			with(func(p *egress.Published) { p.Current = madeAuthority(t, now.Add(30*time.Second), nil) }), egress.PublicationMessage)},
		"a current authority made by a listener whose clock is a minute and a half ahead": {published(t, own,
			with(func(p *egress.Published) { p.Current = madeAuthority(t, now.Add(90*time.Second), nil) }),
			egress.PublicationMessage), "its current authority is not valid yet"},
		"a next authority made by a listener whose clock is a minute and a half ahead": {publication: published(t, own,
			with(func(p *egress.Published) { p.Next = madeAuthority(t, now.Add(90*time.Second), nil) }), egress.PublicationMessage)},
		"a next authority that is not valid until after it takes over": {published(t, own, with(shaped(func(c *x509.Certificate) {
			c.NotBefore = now.Add(2 * time.Hour)
		})), egress.PublicationMessage), "its next authority is not valid yet"},
		"an authority that expired a second ago": {published(t, own, with(func(p *egress.Published) {
			p.Current = madeAuthority(t, now.Add(time.Minute-egress.AuthorityLifetime-time.Second), nil)
		}), egress.PublicationMessage), "its current authority is not valid now"},
	} {
		bundle, err := Verify(c.publication, ca.Pool(), listenerID, hosts, now)
		switch {
		case c.refused == "" && err != nil:
			t.Errorf("%s was refused: %v", name, err)
		case c.refused == "":
			if body := sent(t, c.publication); string(bundle.PEM) != body.Current+body.Next || !bundle.Rotates.Equal(body.Rotates) {
				t.Errorf("%s verified as %q rotating at %v", name, bundle.PEM, bundle.Rotates)
			}
		case err == nil || !strings.Contains(err.Error(), c.refused):
			t.Errorf("%s answered %v; want it refused saying %q", name, err, c.refused)
		}
	}
}

// sent is what a publication says of its authorities.
func sent(t *testing.T, publication []byte) egress.Published {
	t.Helper()
	var pub egress.Publication
	var body egress.Published
	if err := json.Unmarshal(publication, &pub); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(pub.Body, &body); err != nil {
		t.Fatal(err)
	}
	return body
}

// A listener's authorities are read once as it appears and again only as they would have rotated:
// every pin and every readiness check in between is answered from what was read.
func TestEachListenersAuthoritiesAreReadOncePerPeriod(t *testing.T) {
	b := newBench(t)
	first, second := b.replica(t, "10.244.1.5", listenerID), b.replica(t, "10.244.2.6", listenerID)
	b.net.observe([]*discoveryv1.EndpointSlice{slice("a", service, endpoint{"10.244.1.5", true, false},
		endpoint{"10.244.2.6", true, false})})
	ctx := context.Background()
	use := func() {
		for range 5 {
			b.net.settle(ctx)
			if err := b.net.Refusal(); err != nil {
				t.Fatal(err)
			}
			_, _, release := pinned(t, b.net)
			release()
		}
	}
	use()
	b.clock.move(egress.RotationPeriod - clockSkew - time.Second)
	use()
	if a, c := b.reads("10.244.1.5"), b.reads("10.244.2.6"); a != 1 || c != 1 {
		t.Errorf("within a period the listeners were read %d and %d times; want once each", a, c)
	}
	b.clock.move(clockSkew + time.Second)
	use()
	if a, c := b.reads("10.244.1.5"), b.reads("10.244.2.6"); a != 2 || c != 2 {
		t.Errorf("once their authorities rotated the listeners were read %d and %d times in all; want twice each", a, c)
	}
	for range 2 {
		pin, _, release := pinned(t, b.net)
		defer release()
		want := first.pair(t)
		if strings.Contains(pin.Proxy, "10.244.2.6") {
			want = second.pair(t)
		}
		if !bytes.Equal(pin.Authorities, want) {
			t.Errorf("a session pinned to %s after the rotation is not handed the pair its listener publishes now", pin.Proxy)
		}
	}
}

// A listener's clock is never quite this server's. One a little behind still publishes the pair it had
// when this server reads it again at the rotation it named: that pair is trusted on, and read again a
// second later, by when the listener has rotated, so no session is refused across the rotation and none
// pinned before it ends. One further behind is read again a few times, each wait as long as it has lagged.
func TestAListenerWhoseClockIsBehindRotatesWithoutRefusingSessions(t *testing.T) {
	for _, c := range []struct {
		lag   time.Duration
		reads int
	}{{50 * time.Millisecond, 2}, {10 * time.Second, 6}} {
		b := newBench(t)
		r := b.lagging(t, "10.244.1.5", listenerID, c.lag)
		b.net.observe([]*discoveryv1.EndpointSlice{slice("a", service, endpoint{"10.244.1.5", true, false})})
		ctx := context.Background()
		b.net.settle(ctx)
		before := r.pair(t)
		_, gone, release := pinned(t, b.net)
		defer release()
		_, _, rotates, err := r.authorities.Pair()
		if err != nil {
			t.Fatal(err)
		}
		b.clock.move(rotates.Sub(b.clock.now()))
		for read := 1; ; read++ {
			b.net.settle(ctx)
			if err := b.net.Refusal(); err != nil {
				t.Fatalf("a listener %v behind was refused %v after the rotation it named: %v", c.lag,
					b.clock.now().Sub(rotates), err)
			}
			if !bytes.Equal(b.holds("10.244.1.5"), before) {
				break
			}
			if read > c.reads {
				t.Fatalf("a listener %v behind was read again %d times and had still not rotated", c.lag, read)
			}
			b.clock.move(b.net.due())
		}
		if n := b.reads("10.244.1.5"); n != 1+c.reads {
			t.Errorf("a listener %v behind was read %d times across a rotation; want once before and %d times after",
				c.lag, n, c.reads)
		}
		if pin, _, release := pinned(t, b.net); !bytes.Equal(pin.Authorities, r.pair(t)) {
			t.Errorf("once a listener %v behind rotated a session was not handed the pair it publishes", c.lag)
		} else {
			release()
		}
		if closed(gone) || strings.Contains(b.log.String(), "refused") {
			t.Errorf("a listener %v behind ended a session pinned before the rotation %v, or was refused: %s", c.lag,
				closed(gone), b.log.String())
		}
	}
}

// A session pinned once its listener has rotated, though what was last read of it had not, is handed what
// the listener publishes as it is pinned: given the pair from before it would trust its listener for less
// than a period.
func TestASessionPinnedJustAfterItsListenerRotatedIsHandedWhatItPublishesThen(t *testing.T) {
	b := newBench(t)
	r := b.lagging(t, "10.244.1.5", listenerID, 50*time.Millisecond)
	b.net.observe([]*discoveryv1.EndpointSlice{slice("a", service, endpoint{"10.244.1.5", true, false})})
	ctx := context.Background()
	b.net.settle(ctx)
	_, _, rotates, err := r.authorities.Pair()
	if err != nil {
		t.Fatal(err)
	}
	b.clock.move(rotates.Sub(b.clock.now()))
	b.net.settle(ctx)
	b.clock.move(b.net.due() / 2)
	pin, _, release := pinned(t, b.net)
	defer release()
	if !bytes.Equal(pin.Authorities, r.pair(t)) {
		t.Error("a session pinned after its listener rotated, before it was due to be read again, was handed the pair from before")
	}
}

// A listener whose clock is ahead of this server's rotates before this server thinks it is due to, by
// as much as the skew it tolerates. A session pinned in that window and handed the pair read before
// would trust its listener for less than a period and meet a third authority it was never given, so
// within the skew of a rotation every pin reads what the listener publishes then.
func TestASessionPinnedBeforeAListenerWhoseClockIsAheadRotatedIsHandedWhatItPublishesThen(t *testing.T) {
	b := newBench(t)
	r := b.lagging(t, "10.244.1.5", listenerID, -30*time.Second)
	b.net.observe([]*discoveryv1.EndpointSlice{slice("a", service, endpoint{"10.244.1.5", true, false})})
	// First read well into its period, as a listener that has been up a while is: then the rotation it
	// names, not a period from now, is what bounds the read.
	b.clock.move(6 * time.Hour)
	b.net.settle(context.Background())
	before := r.pair(t)
	_, _, rotates, err := r.authorities.Pair()
	if err != nil {
		t.Fatal(err)
	}
	// By this server's clock the rotation it was told of is still 25 seconds off; by the listener's it
	// passed five seconds ago.
	b.clock.move(rotates.Sub(b.clock.now()) - 25*time.Second)
	if bytes.Equal(r.pair(t), before) {
		t.Fatal("the listener whose clock is ahead has not rotated; this does not exercise the window")
	}
	pin, _, release := pinned(t, b.net)
	defer release()
	if !bytes.Equal(pin.Authorities, r.pair(t)) {
		t.Error("a session pinned after its listener rotated by its own clock was handed the pair from before")
	}
}

// Once the coordinator can no longer watch the listeners it cannot see one restart or go away, so no
// session is pinned to what it last saw, however recently that verified. The pool checks this before it
// pins, and the watch can be lost between the two.
func TestNoSessionIsPinnedToAVerifiedListenerOnceTheWatchIsForbidden(t *testing.T) {
	b := newBench(t)
	b.replica(t, "10.244.1.5", listenerID)
	b.net.observe([]*discoveryv1.EndpointSlice{slice("a", service, endpoint{"10.244.1.5", true, false})})
	b.net.settle(context.Background())
	_, _, release := pinned(t, b.net)
	release()
	b.net.noteWatch(apierrors.NewForbidden(schema.GroupResource{Group: "discovery.k8s.io", Resource: "endpointslices"},
		"", errors.New("RBAC: no watch")))
	if _, _, _, err := b.net.Pin(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot be watched") {
		t.Errorf("a session was pinned to a verified listener the coordinator cannot watch: %v", err)
	}
}

// holds is the pair the coordinator would hand a session pinned to the listener at address, as last read.
func (b *bench) holds(address string) []byte {
	b.net.mu.Lock()
	defer b.net.mu.Unlock()
	for _, e := range b.net.listeners {
		if e.address == address && e.bundle != nil {
			return e.bundle.PEM
		}
	}
	return nil
}

// Each session is pinned to the ready listener whose authorities verify with the fewest sessions pinned
// to it, reached at its pod's address on the pool's port, and handed that listener's authorities alone.
// One that is not ready, or whose authorities do not verify, takes none.
func TestASessionIsPinnedToTheReadyListenerWithTheFewestSessions(t *testing.T) {
	b := newBench(t)
	a, c := b.replica(t, "10.244.1.5", listenerID), b.replica(t, "10.244.2.6", listenerID)
	b.replica(t, "10.244.3.7", "spiffe://cluster.local/ns/abom/sa/abom-worker-authoring")
	b.replica(t, "10.244.4.8", listenerID)
	b.net.observe([]*discoveryv1.EndpointSlice{slice("a", service, endpoint{"10.244.1.5", true, false},
		endpoint{"10.244.3.7", true, false}, endpoint{"10.244.4.8", false, false}),
		slice("b", service, endpoint{"10.244.2.6", true, false})})
	b.net.settle(context.Background())
	pairs := map[string][]byte{"http://10.244.1.5:3128": a.pair(t), "http://10.244.2.6:3128": c.pair(t)}
	pin := func(want string) func() {
		t.Helper()
		got, _, release := pinned(t, b.net)
		if got.Proxy != want || !bytes.Equal(got.Authorities, pairs[want]) {
			t.Errorf("a session was pinned to %s; want %s with its own authorities", got.Proxy, want)
		}
		return release
	}
	pin("http://10.244.1.5:3128")
	releaseSecond := pin("http://10.244.2.6:3128")
	pin("http://10.244.1.5:3128")
	// A session's release is counted once, however often it is called.
	releaseSecond()
	releaseSecond()
	pin("http://10.244.2.6:3128")
	pin("http://10.244.2.6:3128")
	pin("http://10.244.1.5:3128")
	if n := b.reads("10.244.4.8"); n != 0 {
		t.Errorf("a listener that is not ready was read %d times", n)
	}
}

// No session begins until a listener publishes authorities this server trusts, and until then the
// refusal says why in words: no listener ready, their authorities not read yet, or each listener and
// what was wrong with what it published. A listener refused is read again a little later, not at once.
func TestNoSessionBeginsUntilAListenerPublishesAuthoritiesThisServerTrusts(t *testing.T) {
	b := newBench(t)
	ctx := context.Background()
	refused := func(want string) {
		t.Helper()
		if err := b.net.Refusal(); err == nil || !strings.Contains(err.Error(), want) ||
			!strings.HasPrefix(err.Error(), "no session can reach Copilot: ") {
			t.Errorf("the refusal is %v; want it to say no session can reach Copilot, and %q", err, want)
		}
		if _, _, _, err := b.net.Pin(ctx); err == nil || !strings.HasPrefix(err.Error(), "no session can reach Copilot: ") {
			t.Errorf("a session was pinned while sessions are refused: %v", err)
		}
	}
	refused("no listener of the egress proxy for authoring sessions is ready")
	r := b.replica(t, "10.244.1.5", "")
	b.net.observe([]*discoveryv1.EndpointSlice{slice("a", service, endpoint{"10.244.1.5", true, false})})
	refused("not read yet")
	b.net.settle(ctx)
	refused("10.244.1.5: 10.244.1.5:4128 answered 503")
	b.mount(t, r, "spiffe://cluster.local/ns/abom/sa/abom-worker-authoring")
	b.net.settle(ctx)
	refused("answered 503")
	b.clock.move(refusedAgain)
	b.net.settle(ctx)
	refused("10.244.1.5: it is signed as spiffe://cluster.local/ns/abom/sa/abom-worker-authoring, not " + listenerID)
	b.mount(t, r, listenerID)
	b.clock.move(refusedAgain)
	b.net.settle(ctx)
	if err := b.net.Refusal(); err != nil {
		t.Errorf("a listener whose authorities verify still refuses sessions: %v", err)
	}
	for _, said := range []string{"refused the authorities the egress listener abom-egress-proxy-10.244.1.5 at 10.244.1.5 publishes",
		"verified the authorities the egress listener abom-egress-proxy-10.244.1.5 at 10.244.1.5 publishes for api.github.com"} {
		if !strings.Contains(b.log.String(), said) {
			t.Errorf("the log does not say %q: %s", said, b.log.String())
		}
	}
}

// A session pinned to a listener that goes away learns so: its pin closes once the listener's endpoint
// is removed or terminating, and not while it is only not ready, and no other session's does.
func TestAPinClosesOnceItsListenerGoesAway(t *testing.T) {
	b := newBench(t)
	b.replica(t, "10.244.1.5", listenerID)
	b.replica(t, "10.244.2.6", listenerID)
	both := func(first, second endpoint) {
		b.net.observe([]*discoveryv1.EndpointSlice{slice("a", service, first, second)})
	}
	both(endpoint{"10.244.1.5", true, false}, endpoint{"10.244.2.6", true, false})
	b.net.settle(context.Background())
	_, firstGone, _ := pinned(t, b.net)
	_, secondGone, _ := pinned(t, b.net)
	both(endpoint{"10.244.1.5", false, false}, endpoint{"10.244.2.6", true, false})
	if closed(firstGone) || closed(secondGone) {
		t.Error("a listener that is only not ready ended the sessions pinned to it")
	}
	both(endpoint{"10.244.1.5", false, true}, endpoint{"10.244.2.6", true, false})
	if !closed(firstGone) || closed(secondGone) {
		t.Errorf("a terminating listener closed its pin %v and the other's %v", closed(firstGone), closed(secondGone))
	}
	b.net.observe(nil)
	if !closed(secondGone) {
		t.Error("a listener removed from its Service left its pin open")
	}
	if !strings.Contains(b.log.String(), "the egress listener abom-egress-proxy-10.244.1.5 at 10.244.1.5 went away") {
		t.Errorf("the log does not say the listener went away: %s", b.log.String())
	}
}

// A listener whose process restarts has made new authorities, which nothing pinned to it before trusts.
// Its endpoint is not ready until the restarted listener is, so what it publishes is read again once it
// is ready, and where that does not go on from what it published before, the sessions pinned to it learn
// their listener went away, and new ones are handed what it publishes now. A listener only briefly not
// ready goes on, and so do its sessions; a rotation goes on from the pair before.
func TestAListenerThatRestartsEndsTheSessionsPinnedToIt(t *testing.T) {
	b := newBench(t)
	b.replica(t, "10.244.1.5", listenerID)
	ready := slice("a", service, endpoint{"10.244.1.5", true, false})
	unready := slice("a", service, endpoint{"10.244.1.5", false, false})
	flap := func() {
		b.net.changed(ready, unready)
		b.net.observe([]*discoveryv1.EndpointSlice{unready})
		b.net.changed(unready, ready)
		b.net.observe([]*discoveryv1.EndpointSlice{ready})
		b.net.settle(context.Background())
	}
	b.net.observe([]*discoveryv1.EndpointSlice{ready})
	b.net.settle(context.Background())
	_, before, _ := pinned(t, b.net)
	flap()
	if n := b.reads("10.244.1.5"); n != 2 || closed(before) {
		t.Errorf("a listener briefly not ready was read %d times, its pin closed %v; want read again, its session on",
			n, closed(before))
	}
	restarted := b.replica(t, "10.244.1.5", listenerID)
	flap()
	if !closed(before) {
		t.Error("a session pinned to a listener that restarted was not told it went away")
	}
	pin, after, _ := pinned(t, b.net)
	if !bytes.Equal(pin.Authorities, restarted.pair(t)) || closed(after) {
		t.Error("a session pinned after the restart is not handed what the listener publishes now")
	}
	b.clock.move(egress.RotationPeriod)
	b.net.settle(context.Background())
	if b.reads("10.244.1.5") != 2 || closed(after) {
		t.Errorf("a rotation was read %d times in all and ended the session pinned before it %v", b.reads("10.244.1.5"),
			closed(after))
	}
	if !strings.Contains(b.log.String(), "abom-egress-proxy-10.244.1.5 at 10.244.1.5 restarted") {
		t.Errorf("the log does not say the listener restarted: %s", b.log.String())
	}
}

// closed reports whether a pin's gone has closed.
func closed(gone <-chan struct{}) bool {
	select {
	case <-gone:
		return true
	default:
		return false
	}
}

// The listeners are the endpoints of their Service the API server says are ready, read at each pod's
// address on the port named for publishing them, and an endpoint of another Service is none of them.
// The watch follows them as they change.
func TestTheListenersAreTheReadyEndpointsOfTheirService(t *testing.T) {
	b := newBench(t)
	b.replica(t, "10.244.1.5", listenerID)
	b.replica(t, "10.244.9.9", listenerID)
	client := fake.NewSimpleClientset(slice("listeners", service, endpoint{"10.244.1.5", true, false}),
		slice("other", "abom", endpoint{"10.244.9.9", true, false}))
	// The fake sends a watch only what is written after it, so each change below is made once, after it.
	var watching atomic.Bool
	client.PrependWatchReactor("endpointslices", func(action k8stesting.Action) (bool, kwatch.Interface, error) {
		var opts metav1.ListOptions
		if a, ok := action.(k8stesting.WatchActionImpl); ok {
			opts = a.ListOptions
		}
		w, err := client.Tracker().Watch(action.GetResource(), action.GetNamespace(), opts)
		watching.Store(err == nil)
		return true, w, err
	})
	b.net.Client = client
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.net.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	waittest.Until(t, "the listeners to be watched", watching.Load)
	waittest.Until(t, "the listener's authorities to be verified", func() bool { return b.net.Refusal() == nil })
	b.mu.Lock()
	urls := strings.Join(b.urls, " ")
	b.mu.Unlock()
	if urls != "http://10.244.1.5:4128/authority" {
		t.Errorf("the coordinator read %s; want only the listener's own publication", urls)
	}
	update := func(e endpoint) {
		t.Helper()
		if _, err := client.DiscoveryV1().EndpointSlices("abom").Update(ctx, slice("listeners", service, e),
			metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	_, restarted, release := pinned(t, b.net)
	defer release()
	b.replica(t, "10.244.1.5", listenerID)
	update(endpoint{"10.244.1.5", false, false})
	update(endpoint{"10.244.1.5", true, false})
	waittest.Until(t, "the pin to close once its listener restarted", func() bool { return closed(restarted) })
	waittest.Until(t, "the restarted listener's authorities to be verified", func() bool { return b.net.Refusal() == nil })
	_, gone, release := pinned(t, b.net)
	defer release()
	update(endpoint{"10.244.1.5", false, true})
	waittest.Until(t, "the pin to close once its listener is terminating", func() bool { return closed(gone) })
}

// A publication read while a listener was ready is stale once that listener goes unready: it may
// have restarted and be holding other authorities by the time the read answers. Keeping that answer
// would hand a new session authorities the listener no longer has, and would not end the sessions
// that trusted the old ones.
func TestAPublicationReadBeforeAListenerWentUnreadyIsDiscarded(t *testing.T) {
	b := newBench(t)
	b.replica(t, "10.244.1.5", listenerID)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var first []byte
	read := b.fetch
	b.net.Fetch = func(ctx context.Context, raw string) ([]byte, error) {
		var held bool
		once.Do(func() {
			held = true
			var err error
			first, err = read(ctx, raw)
			if err != nil {
				t.Errorf("the first read: %v", err)
			}
			close(started)
			<-release
		})
		if held {
			return append([]byte(nil), first...), nil
		}
		return read(ctx, raw)
	}
	client := fake.NewSimpleClientset(slice("listeners", service, endpoint{"10.244.1.5", true, false}))
	client.PrependWatchReactor("endpointslices", func(action k8stesting.Action) (bool, kwatch.Interface, error) {
		var opts metav1.ListOptions
		if a, ok := action.(k8stesting.WatchActionImpl); ok {
			opts = a.ListOptions
		}
		w, err := client.Tracker().Watch(action.GetResource(), action.GetNamespace(), opts)
		return true, w, err
	})
	b.net.Client = client
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.net.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	waittest.Until(t, "a read of the listener to have started", func() bool {
		select {
		case <-started:
			return true
		default:
			return false
		}
	})
	update := func(ready bool) {
		t.Helper()
		if _, err := client.DiscoveryV1().EndpointSlices("abom").Update(ctx, slice("listeners", service,
			endpoint{"10.244.1.5", ready, false}), metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	update(false)
	waittest.Until(t, "the unready listener to invalidate what was being read", func() bool {
		b.net.mu.Lock()
		defer b.net.mu.Unlock()
		for _, e := range b.net.listeners {
			// ready stays as the list last read it until that read returns; the generation is what
			// the update itself advances, and what makes the answer in flight stale.
			if e.address == "10.244.1.5" && e.generation > 0 {
				return true
			}
		}
		return false
	})
	// The listener restarted while the read was in flight: what it publishes now is not what the
	// read already holds.
	b.replica(t, "10.244.1.5", listenerID)
	update(true)
	close(release)
	waittest.Until(t, "the listener's authorities after the restart to be verified", func() bool {
		return b.net.Refusal() == nil
	})
	pin, _, releasePin := pinned(t, b.net)
	defer releasePin()
	current := b.replicas["10.244.1.5"].pair(t)
	if string(pin.Authorities) == string(first) || string(pin.Authorities) != string(current) {
		t.Errorf("a session was pinned to authorities read before the listener went unready")
	}
}

// Reading what a listener publishes leaves no connection open: reads come once a period, or every half
// minute while it is refused, and a connection left idle by each would have the listener, on its small
// memory, holding thousands a day.
func TestReadingAListenerLeavesNoConnectionOpen(t *testing.T) {
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		switch state {
		case http.StateNew:
			open[c] = true
		case http.StateClosed, http.StateHijacked:
			delete(open, c)
		}
	}
	srv.Start()
	defer srv.Close()
	for range 20 {
		if _, err := fetchHTTP(context.Background(), srv.URL+"/authority"); err != nil {
			t.Fatal(err)
		}
	}
	waittest.Until(t, "every connection 20 reads made to be closed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(open) == 0
	})
}

// A list of the listeners is not a watch of them. A coordinator allowed to list and forbidden to
// watch would otherwise keep the list it first read, and miss a listener that restarted or went
// away. It refuses every session, saying the watch is forbidden, and keeps trying the watch.
func TestAWatchTheCoordinatorMayNotOpenRefusesSessionsWhileItRetries(t *testing.T) {
	b := newBench(t)
	client := fake.NewSimpleClientset(slice("listeners", service, endpoint{"10.244.1.5", true, false}))
	var watches atomic.Int32
	client.PrependWatchReactor("endpointslices", func(k8stesting.Action) (bool, kwatch.Interface, error) {
		watches.Add(1)
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "discovery.k8s.io", Resource: "endpointslices"},
			"", errors.New("RBAC: no watch"))
	})
	b.net.Client = client
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.net.Watch(ctx); err != nil && !strings.Contains(err.Error(), "forbidden") {
		t.Fatal(err)
	}
	waittest.Until(t, "sessions to be refused because the watch is forbidden", func() bool {
		err := b.net.Refusal()
		return err != nil && strings.Contains(err.Error(), "cannot be watched") && strings.Contains(err.Error(), "forbidden")
	})
	waittest.Until(t, "the forbidden watch to be retried", func() bool { return watches.Load() >= 2 })
}

// A coordinator the API server will not let watch the listeners refuses every session, saying so,
// rather than waiting for ever on a watch that retries quietly.
func TestACoordinatorNotAllowedToWatchTheListenersRefusesSessionsSayingSo(t *testing.T) {
	b := newBench(t)
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "endpointslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "discovery.k8s.io", Resource: "endpointslices"},
			"", errors.New("RBAC: no list"))
	})
	b.net.Client = client
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.net.Watch(ctx); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("a coordinator forbidden to watch the listeners started watching as %v", err)
	}
	if err := b.net.Refusal(); err == nil || !strings.Contains(err.Error(), "cannot be watched") {
		t.Errorf("sessions are refused as %v; want it to say the listeners cannot be watched", err)
	}
}
