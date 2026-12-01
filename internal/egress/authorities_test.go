package egress

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// clock is a time a test moves by hand.
type clock struct{ at time.Time }

func (c *clock) now() time.Time { return c.at }

// rotating is a pair of authorities for api.github.com on a clock the test moves, rotating every period.
func rotating(t *testing.T, period time.Duration) (*Authorities, *clock) {
	t.Helper()
	c := &clock{at: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	a, err := NewAuthorities([]string{"api.github.com"}, period, c.now)
	if err != nil {
		t.Fatal(err)
	}
	return a, c
}

// trusting is a pool of the certificates in pemBytes, as a client told to trust them holds them.
func trusting(t *testing.T, pemBytes ...[]byte) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	for _, b := range pemBytes {
		if !pool.AppendCertsFromPEM(b) {
			t.Fatalf("no certificate in %q", b)
		}
	}
	return pool
}

// presented verifies what a presents for api.github.com at the clock's time against roots.
func presented(t *testing.T, a *Authorities, c *clock, roots *x509.CertPool) error {
	t.Helper()
	leaf, err := a.Leaf("api.github.com")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(leaf.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	_, err = cert.Verify(x509.VerifyOptions{DNSName: "api.github.com", Roots: roots, CurrentTime: c.at})
	return err
}

// A session's agent is told to trust the two authorities its listener published as it launched, and
// nothing about them changes while it runs: whatever the listener presents must verify against that
// pair for a whole period after, however the period falls, so a session no longer than a period never
// meets a certificate it was not told to trust.
func TestASessionTrustingThePairItWasGivenWorksForAWholePeriod(t *testing.T) {
	const period = 8 * time.Hour
	for _, launched := range []time.Duration{0, time.Minute, period / 2, period - time.Second} {
		a, c := rotating(t, period)
		c.at = c.at.Add(launched)
		current, next, _, err := a.Pair()
		if err != nil {
			t.Fatal(err)
		}
		trusted := trusting(t, current, next)
		for _, later := range []time.Duration{0, time.Second, period / 2, period - time.Second, period} {
			c.at = c.at.Add(later)
			if err := presented(t, a, c, trusted); err != nil {
				t.Errorf("a session launched %v into a period, %v later, does not trust what it is presented: %v",
					launched, later, err)
			}
			c.at = c.at.Add(-later)
		}
	}
}

// As a period ends the next authority becomes the current one and signs afresh, and another is made to
// follow it: a certificate signed before is not presented again, or a session launched since would be
// shown one from an authority it was never given.
func TestARotationSignsAfreshAndPublishesTheNext(t *testing.T) {
	const period = 8 * time.Hour
	a, c := rotating(t, period)
	current, next, rotates, err := a.Pair()
	if err != nil {
		t.Fatal(err)
	}
	if !rotates.Equal(c.at.Add(period)) {
		t.Errorf("the pair made at %v rotates at %v; want a period later", c.at, rotates)
	}
	before, err := a.Leaf("api.github.com")
	if err != nil {
		t.Fatal(err)
	}
	c.at = rotates
	nowCurrent, nowNext, nowRotates, err := a.Pair()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(nowCurrent, next) || bytes.Equal(nowNext, next) || bytes.Equal(nowNext, current) {
		t.Error("after the period the next authority is not the current one, followed by a new one")
	}
	if !nowRotates.Equal(rotates.Add(period)) {
		t.Errorf("the rotation at %v next rotates at %v; want a period later", rotates, nowRotates)
	}
	after, err := a.Leaf("api.github.com")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(after.Certificate[0], before.Certificate[0]) {
		t.Error("the certificate signed before the rotation is still presented after it")
	}
	if err := presented(t, a, c, trusting(t, nowCurrent)); err != nil {
		t.Errorf("what is presented after the rotation is not signed by the current authority: %v", err)
	}
	// A listener nobody asked for longer than two periods holds nothing any session still trusts.
	c.at = c.at.Add(3 * period)
	stale, _, _, err := a.Pair()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(stale, nowCurrent) || bytes.Equal(stale, nowNext) {
		t.Error("an authority made two periods ago still signs")
	}
}

// Every authority a listener makes lives a day from a minute before it was made, may sign only the
// hosts it reads and no other authority, and does nothing but sign: a copy of one is no use against
// any other host, nor for long.
func TestEveryAuthorityIsADaysConstrainedCAAndNothingMore(t *testing.T) {
	a, c := rotating(t, 8*time.Hour)
	var all [][]byte
	for range 4 {
		current, next, rotates, err := a.Pair()
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, current, next)
		c.at = rotates
	}
	for _, p := range all {
		block, _ := pem.Decode(p)
		ca, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case !ca.IsCA || !ca.BasicConstraintsValid || ca.MaxPathLen != 0 || !ca.MaxPathLenZero:
			t.Errorf("%s may sign another authority", ca.Subject)
		case !ca.PermittedDNSDomainsCritical || !slices.Equal(ca.PermittedDNSDomains, []string{"api.github.com"}):
			t.Errorf("%s may sign %v, critical %v", ca.Subject, ca.PermittedDNSDomains, ca.PermittedDNSDomainsCritical)
		case ca.KeyUsage != x509.KeyUsageCertSign || len(ca.ExtKeyUsage) != 0:
			t.Errorf("%s may do more than sign certificates: %v, %v", ca.Subject, ca.KeyUsage, ca.ExtKeyUsage)
		case ca.NotAfter.Sub(ca.NotBefore) != AuthorityLifetime:
			t.Errorf("%s lives %v", ca.Subject, ca.NotAfter.Sub(ca.NotBefore))
		}
	}
	if _, err := a.Leaf("github.com"); err == nil {
		t.Error("the authorities signed a host the listener does not read")
	}
}

// signing is an identity a test signs a publication as, its chain a placeholder nothing here verifies.
type signing struct{ key *ecdsa.PrivateKey }

func (s signing) Sign(_ context.Context, message []byte) ([]byte, error) {
	sum := sha256.Sum256(message)
	return ecdsa.SignASN1(rand.Reader, s.key, sum[:])
}

func (signing) ChainPEM() string { return "chain" }

// A listener publishes both its authorities, signed by its own identity over a digest only a
// publication's carries, with the chain that vouches for that identity, so the coordinator trusts only
// what this listener holds; and it says it cannot until it has an identity.
func TestAListenerPublishesItsAuthoritiesSignedByItsIdentity(t *testing.T) {
	a, c := rotating(t, 8*time.Hour)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var identity Identity
	srv := httptest.NewServer(a.Publish(func() (Identity, error) {
		if identity == nil {
			return nil, errors.New("no SVID is mounted yet")
		}
		return identity, nil
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a listener with no identity answered %d; want 503", resp.StatusCode)
	}

	identity = signing{key}
	resp, err = http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var pub Publication
	if err := json.NewDecoder(resp.Body).Decode(&pub); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the publication answered %d: %v", resp.StatusCode, err)
	}
	sum := sha256.Sum256(PublicationMessage(pub.Body))
	if !ecdsa.VerifyASN1(&key.PublicKey, sum[:], pub.Signature) || pub.Chain != "chain" {
		t.Error("the publication is not signed by the listener's identity, beside its chain")
	}
	plain := sha256.Sum256(pub.Body)
	if ecdsa.VerifyASN1(&key.PublicKey, plain[:], pub.Signature) ||
		!strings.HasPrefix(string(PublicationMessage(pub.Body)), PublicationDomain) {
		t.Error("the signature is over the body's bytes alone, which another statement could share")
	}
	var body Published
	if err := json.Unmarshal(pub.Body, &body); err != nil {
		t.Fatal(err)
	}
	current, next, rotates, err := a.Pair()
	if err != nil {
		t.Fatal(err)
	}
	if body.Current != string(current) || body.Next != string(next) || !body.Rotates.Equal(rotates) ||
		!slices.Equal(body.Hosts, []string{"api.github.com"}) {
		t.Errorf("the publication says %+v at %v", body, c.at)
	}
}

// An authority's key is held in memory alone: nothing a listener publishes carries it, in any
// encoding.
func TestNoAuthoritysKeyLeavesTheListener(t *testing.T) {
	a, _ := rotating(t, 8*time.Hour)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Publish(func() (Identity, error) { return signing{key}, nil }))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var published bytes.Buffer
	_, _ = published.ReadFrom(resp.Body)
	resp.Body.Close()
	var pub Publication
	if err := json.Unmarshal(published.Bytes(), &pub); err != nil {
		t.Fatal(err)
	}
	said := published.String() + string(pub.Body)
	a.mu.Lock()
	keys := []*ecdsa.PrivateKey{a.current.key, a.next.key}
	a.mu.Unlock()
	for _, k := range keys {
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		sec, err := x509.MarshalECPrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := k.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		for _, form := range [][]byte{der, sec, raw} {
			if strings.Contains(said, string(form)) || strings.Contains(said, base64.StdEncoding.EncodeToString(form)) {
				t.Error("the publication carries an authority's key")
			}
		}
	}
	if strings.Contains(said, "PRIVATE KEY") {
		t.Error("the publication carries a private key")
	}
}
