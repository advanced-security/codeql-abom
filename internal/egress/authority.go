package egress

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
)

// Authority signs the certificates the egress proxy presents for the hosts it reads. It is made
// fresh, its key never leaves the process, and its name constraints let it sign only those hosts and
// no IP address, so the certificate a child trusts vouches for nothing else.
type Authority struct {
	hosts []string
	cert  *x509.Certificate
	key   *ecdsa.PrivateKey
	pem   []byte

	mu     sync.Mutex
	leaves map[string]*tls.Certificate
}

// AuthorityLifetime is how long an authority is valid, from a minute before it is made.
const AuthorityLifetime = 24 * time.Hour

// everyAddress is every IPv4 and IPv6 address, which an authority excludes: its permitted DNS names
// constrain only DNS names, and would let it sign a certificate for any address.
var everyAddress = []*net.IPNet{
	{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 8*net.IPv4len)},
	{IP: net.IPv6zero, Mask: net.CIDRMask(0, 8*net.IPv6len)},
}

// SubdomainsOf is each host as a DNS constraint on the names beneath it alone. A permitted name covers
// the name and everything under it, so an authority excludes these to sign for the hosts themselves.
func SubdomainsOf(hosts []string) []string {
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, "."+h)
	}
	return out
}

// NewAuthority makes an authority for hosts, valid for a day.
func NewAuthority(hosts []string) (*Authority, error) { return newAuthority(hosts, time.Now()) }

// newAuthority makes an authority for hosts at now.
func newAuthority(hosts []string, now time.Time) (*Authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:                serial(),
		Subject:                     pkix.Name{CommonName: "ABOM egress, " + strings.Join(hosts, ", ")},
		NotBefore:                   now.Add(-time.Minute),
		NotAfter:                    now.Add(-time.Minute).Add(AuthorityLifetime),
		IsCA:                        true,
		BasicConstraintsValid:       true,
		MaxPathLenZero:              true,
		KeyUsage:                    x509.KeyUsageCertSign,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         slices.Clone(hosts),
		ExcludedDNSDomains:          SubdomainsOf(hosts),
		ExcludedIPRanges:            everyAddress,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("creating the egress authority: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &Authority{
		hosts: slices.Clone(hosts), cert: cert, key: key,
		pem:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		leaves: map[string]*tls.Certificate{},
	}, nil
}

// CertPEM is the authority's certificate, which the proxy's clients are told to trust.
func (a *Authority) CertPEM() []byte { return slices.Clone(a.pem) }

// Leaf is the certificate the proxy presents for host, signed once and kept.
func (a *Authority) Leaf(host string) (*tls.Certificate, error) {
	if !slices.Contains(a.hosts, host) {
		return nil, fmt.Errorf("the egress authority does not sign %s", host)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.leaves[host]; ok {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    a.cert.NotBefore,
		NotAfter:     a.cert.NotAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &key.PublicKey, a.key)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	a.leaves[host] = c
	return c, nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return n
}
