package egress

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Signer signs the certificate the proxy presents for a host it reads.
type Signer interface {
	Leaf(host string) (*tls.Certificate, error)
}

// RotationPeriod is how long one of a listener's authorities signs before the next takes over. A
// client told to trust the current and the next keeps working for at least this long.
const RotationPeriod = 8 * time.Hour

// Authorities are a listener's two authorities for the hosts it reads. The current one signs every
// certificate the proxy presents; as each period ends the next takes over, signing afresh, and another
// is made to follow it. Both are published, so a client trusting the pair it was given keeps working
// across one rotation. Their keys never leave the process.
type Authorities struct {
	hosts  []string
	period time.Duration
	now    func() time.Time

	mu            sync.Mutex
	current, next *Authority
	rotates       time.Time
}

var _ Signer = (*Authorities)(nil)

// NewAuthorities makes the first two authorities for hosts, which rotate every period by now's clock;
// nil is the wall clock. A period is at most a third of an authority's life: one as next, one as
// current, and one to spare.
func NewAuthorities(hosts []string, period time.Duration, now func() time.Time) (*Authorities, error) {
	if period <= 0 || 3*period > AuthorityLifetime {
		return nil, fmt.Errorf("an authority lives %v, which three periods of %v do not fit", AuthorityLifetime, period)
	}
	if now == nil {
		now = time.Now
	}
	a := &Authorities{hosts: slices.Sorted(slices.Values(hosts)), period: period, now: now}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a, a.renew(now())
}

// renew makes both authorities afresh at now; called holding mu.
func (a *Authorities) renew(now time.Time) error {
	current, err := newAuthority(a.hosts, now)
	if err != nil {
		return err
	}
	next, err := newAuthority(a.hosts, now)
	if err != nil {
		return err
	}
	a.current, a.next, a.rotates = current, next, now.Add(a.period)
	return nil
}

// settle rotates as many times as the clock says are due; called holding mu. Two periods unseen leave
// nothing any client was given in time to still trust, so both are made afresh.
func (a *Authorities) settle() error {
	now := a.now()
	switch {
	case now.Before(a.rotates):
		return nil
	case !now.Before(a.rotates.Add(a.period)):
		return a.renew(now)
	}
	next, err := newAuthority(a.hosts, now)
	if err != nil {
		return err
	}
	a.current, a.next, a.rotates = a.next, next, a.rotates.Add(a.period)
	return nil
}

// Leaf is the certificate presented for host, signed by the current authority.
func (a *Authorities) Leaf(host string) (*tls.Certificate, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.settle(); err != nil {
		return nil, err
	}
	return a.current.Leaf(host)
}

// Pair is the current and the next authority's certificates, as PEM, and when the next takes over.
func (a *Authorities) Pair() (current, next []byte, rotates time.Time, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.settle(); err != nil {
		return nil, nil, time.Time{}, err
	}
	return a.current.CertPEM(), a.next.CertPEM(), a.rotates, nil
}

// PublicationDomain begins what a listener's identity signs over its authorities, so nothing else
// that identity signs can be taken for them, nor they for anything else.
const PublicationDomain = "abom-egress-authorities:"

// PublicationMessage is what a listener's identity signs for a publication's body: the domain, then
// the body's SHA-256.
func PublicationMessage(body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(PublicationDomain + hex.EncodeToString(sum[:]))
}

// Published is what a listener says of its authorities: the hosts they sign for, each one's
// certificate as PEM, and when the next takes over.
type Published struct {
	Hosts   []string  `json:"hosts"`
	Current string    `json:"current"`
	Next    string    `json:"next"`
	Rotates time.Time `json:"rotates"`
}

// Publication is Published as a listener serves it: the body exactly as signed, the signature over
// PublicationMessage(Body) by its identity's key, and that identity's certificate chain, leaf first.
type Publication struct {
	Body      []byte `json:"body"`
	Signature []byte `json:"signature"`
	Chain     string `json:"chain"`
}

// Identity signs what a listener publishes: its SPIFFE identity's key, and the chain vouching for it.
type Identity interface {
	Sign(ctx context.Context, message []byte) ([]byte, error)
	ChainPEM() string
}

// Publish serves the authorities signed as the identity identity answers, read again for each request,
// since an identity rotates; while there is none, it answers 503.
func (a *Authorities) Publish(identity func() (Identity, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := identity()
		if err == nil && id == nil {
			err = errors.New("none is mounted")
		}
		if err != nil {
			http.Error(w, "this listener has no identity to sign its authorities with yet: "+err.Error(),
				http.StatusServiceUnavailable)
			return
		}
		current, next, rotates, err := a.Pair()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		body, err := json.Marshal(Published{Hosts: a.hosts, Current: string(current), Next: string(next),
			Rotates: rotates.UTC()})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sig, err := id.Sign(r.Context(), PublicationMessage(body))
		if err != nil {
			http.Error(w, "signing the authorities: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		out, err := json.Marshal(Publication{Body: body, Signature: sig, Chain: id.ChainPEM()})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(out)
	})
}
