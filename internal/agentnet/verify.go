package agentnet

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/egress"
	"github.com/advanced-security/codeql-abom/internal/execution"
)

// Bundle is what a listener published and this server verified: the certificates of its current and
// next authority, as PEM, which a session pinned to it trusts, and when the next takes over.
type Bundle struct {
	PEM     []byte
	Rotates time.Time
	// until is when these are read again, and the latest they may be handed to a session: once the next
	// has taken over, a session given this pair would not trust it for a whole period. A listener whose
	// clock is behind this server's still publishes them a moment past Rotates; they are then read again
	// before each session is handed them.
	until time.Time
	// current and next are each authority's certificate, as published.
	current, next string
}

// follows reports whether what b's listener publishes now goes on from what it published as was: the
// same pair, or the pair after one rotation. A listener whose current authority is neither has made new
// ones, and nothing given was trusts it.
func (b Bundle) follows(was Bundle) bool { return b.current == was.current || b.current == was.next }

// clockSkew is how far a listener's clock may be from this server's, either way. One behind publishes a
// rotation a moment past, and one ahead authorities whose lives begin a moment hence; neither lengthens an
// authority's life, nor what it may sign.
const clockSkew = time.Minute

// Verify reads what a listener published: signed as identity, the SPIFFE ID its chain to roots names,
// over a digest only a publication carries; and each of its two authorities a certificate authority that
// may sign hosts exactly, nothing but certificates and no other authority, living no more than a day,
// valid at now and for as long as a session given them now would trust them. The listener's clock may be
// clockSkew either side of now.
func Verify(publication []byte, roots *x509.CertPool, identity string, hosts []string, now time.Time) (Bundle, error) {
	var pub egress.Publication
	if err := json.Unmarshal(publication, &pub); err != nil || len(pub.Body) == 0 || len(pub.Signature) == 0 ||
		pub.Chain == "" {
		return Bundle{}, errors.New("what it serves is not a publication of authorities")
	}
	id, key, err := execution.VerifyChain(pub.Chain, roots, now)
	if err != nil {
		return Bundle{}, fmt.Errorf("its identity does not verify: %w", err)
	}
	if id != identity {
		return Bundle{}, fmt.Errorf("it is signed as %s, not %s", id, identity)
	}
	sum := sha256.Sum256(egress.PublicationMessage(pub.Body))
	if !ecdsa.VerifyASN1(key, sum[:], pub.Signature) {
		return Bundle{}, errors.New("its signature is not its identity's over what it publishes")
	}
	var body egress.Published
	if err := json.Unmarshal(pub.Body, &body); err != nil {
		return Bundle{}, fmt.Errorf("what it signed is not a publication of authorities: %w", err)
	}
	if body.Rotates.Before(now.Add(-clockSkew)) {
		return Bundle{}, fmt.Errorf("it says its authorities rotated at %s, more than %v ago", body.Rotates.UTC().Format(time.RFC3339),
			clockSkew)
	}
	// A session given the pair now trusts the current from now until the next takes over, and the next from
	// then for a period after. The certificate it is handed is checked by the agent's own clock, which is
	// this server's, so the current must already be valid, and the next by the time it takes over.
	takesOver := body.Rotates
	if !takesOver.After(now) {
		takesOver = now
	}
	for _, a := range []struct {
		which, pem  string
		from, until time.Time
	}{{"current", body.Current, now, body.Rotates}, {"next", body.Next, takesOver, body.Rotates.Add(egress.RotationPeriod)}} {
		if err := authority(a.pem, hosts, now, a.from, a.until); err != nil {
			return Bundle{}, fmt.Errorf("its %s authority %w", a.which, err)
		}
	}
	// A listener whose clock is ahead rotates by this server's clock up to clockSkew before the rotation
	// it names, so what was read is trusted no later than then: within that skew of it every read is
	// taken afresh, and a pin is handed what the listener publishes at that moment.
	until := earliest(body.Rotates.Add(-clockSkew), now.Add(egress.RotationPeriod))
	switch {
	case !body.Rotates.After(now):
		// Its clock is behind, and it has not rotated yet: read again in as long as it has lagged, a
		// second at least, until it has.
		until = now.Add(max(time.Second, now.Sub(body.Rotates)))
	case !until.After(now):
		until = now
	}
	return Bundle{PEM: []byte(body.Current + body.Next), Rotates: body.Rotates, until: until, current: body.Current,
		next: body.Next}, nil
}

// authority checks one published authority, refusing it naming what is wrong. A session trusts it from
// from until until, and it must be valid by then, as the agent's clock reads it.
func authority(text string, hosts []string, now, from, until time.Time) error {
	block, rest := pem.Decode([]byte(text))
	if block == nil || block.Type != "CERTIFICATE" || strings.TrimSpace(string(rest)) != "" {
		return errors.New("is not one certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("does not parse: %w", err)
	}
	permitted := slices.Sorted(slices.Values(cert.PermittedDNSDomains))
	switch want := slices.Sorted(slices.Values(hosts)); {
	case !cert.IsCA || !cert.BasicConstraintsValid:
		return errors.New("is not a certificate authority")
	case cert.MaxPathLen != 0 || !cert.MaxPathLenZero:
		return errors.New("may sign other authorities")
	case !slices.Equal(permitted, want):
		return fmt.Errorf("may sign %s, not exactly %s", names(permitted), names(want))
	case !cert.PermittedDNSDomainsCritical:
		return errors.New("does not hold its names critical, so a client may ignore them")
	case !excludesAll(cert.ExcludedDNSDomains, egress.SubdomainsOf(hosts)):
		return errors.New("may sign for a subdomain of its host, which a permitted DNS name also covers")
	case !excludesEveryAddress(cert.ExcludedIPRanges):
		return errors.New("may sign for an IP address, which its DNS names do not constrain")
	case cert.KeyUsage != x509.KeyUsageCertSign:
		return errors.New("may do more than sign certificates")
	case cert.NotAfter.Sub(cert.NotBefore) > egress.AuthorityLifetime:
		return fmt.Errorf("lives %v, more than %v", cert.NotAfter.Sub(cert.NotBefore), egress.AuthorityLifetime)
	case now.After(cert.NotAfter):
		return fmt.Errorf("is not valid now: from %s until %s", cert.NotBefore.UTC().Format(time.RFC3339),
			cert.NotAfter.UTC().Format(time.RFC3339))
	case from.Before(cert.NotBefore):
		return fmt.Errorf("is not valid yet: from %s, when a session is first to trust it at %s",
			cert.NotBefore.UTC().Format(time.RFC3339), from.UTC().Format(time.RFC3339))
	case cert.NotAfter.Before(until):
		return fmt.Errorf("ends at %s, before %s, while a session given it now would still trust it",
			cert.NotAfter.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339))
	}
	return nil
}

// excludesAll reports whether excluded holds every name in want.
func excludesAll(excluded, want []string) bool {
	for _, w := range want {
		if !slices.Contains(excluded, w) {
			return false
		}
	}
	return true
}

// excludesEveryAddress reports whether ranges hold all of IPv4 and all of IPv6.
func excludesEveryAddress(ranges []*net.IPNet) bool {
	var v4, v6 bool
	for _, r := range ranges {
		switch ones, bits := r.Mask.Size(); {
		case ones != 0:
		case bits == 8*net.IPv4len:
			v4 = true
		case bits == 8*net.IPv6len:
			v6 = true
		}
	}
	return v4 && v6
}

// names are hosts as a sentence names them.
func names(hosts []string) string {
	if len(hosts) == 0 {
		return "nothing"
	}
	return strings.Join(hosts, " and ")
}

func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
