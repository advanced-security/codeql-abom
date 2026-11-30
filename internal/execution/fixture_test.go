package execution

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DirStore is an object store in a directory.
type DirStore string

func (d DirStore) path(key string) (string, error) {
	clean := path.Clean(key)
	if clean != key || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return "", fmt.Errorf("object key %q is not a plain relative key", key)
	}
	return filepath.Join(string(d), filepath.FromSlash(clean)), nil
}

func (d DirStore) Put(_ context.Context, key string, body []byte) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	// Whole or absent, as S3 answers: a report polled while it is written must never read empty.
	tmp, err := os.CreateTemp(filepath.Dir(p), ".put-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), p)
}

func (d DirStore) Delete(_ context.Context, keys []string) error {
	for _, key := range keys {
		p, err := d.path(key)
		if err != nil {
			return err
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (d DirStore) Get(_ context.Context, key string, limit int64) ([]byte, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading %s: %w", key, errNotFound)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(key, f, limit)
}

// InProcess launches each attempt's worker as a goroutine of this process, with an attestor holding the
// attempt's secrets across a socket as one does in a pod: the worker keeps none of them.
type InProcess struct {
	// Worker makes what one attempt's attestor holds, from what was lent to the attempt, and its worker.
	Worker func(lent map[string]string) (Secrets, *Worker, error)
	// After runs once the worker has finished, as a test's hook to tamper with what it wrote.
	After func(objects ObjectStore, attempt string)

	mu   sync.Mutex
	done map[string]chan error
	stop map[string]context.CancelFunc
}

func (p *InProcess) Start(ctx context.Context, l Launch) error {
	secrets, w, err := p.Worker(l.Secrets)
	if err != nil {
		return err
	}
	// The attestor's context is not the worker's, as an attestor outlives its pod's worker being stopped.
	attestor, closeAttestor, err := serveApart(Hold(l.Grant, secrets))
	if err != nil {
		return err
	}
	w.Attestor = attestor
	ch := make(chan error, 1)
	ctx, cancel := context.WithCancel(ctx)
	p.mu.Lock()
	if p.done == nil {
		p.done, p.stop = map[string]chan error{}, map[string]context.CancelFunc{}
	}
	p.done[l.Attempt], p.stop[l.Attempt] = ch, cancel
	p.mu.Unlock()
	go func() {
		err := w.Run(ctx)
		closeAttestor()
		if p.After != nil {
			p.After(secrets.Objects, l.Attempt)
		}
		ch <- err
	}()
	return nil
}

// serveApart serves a on a socket of its own, answering the worker's side of it and how to stop it.
func serveApart(a Attestor) (Attestor, func(), error) {
	dir, err := os.MkdirTemp("", "abom-attest")
	if err != nil {
		return nil, nil, err
	}
	socket := filepath.Join(dir, "attestor.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	serving, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeAttestor(serving, ln, a) }()
	return DialAttestor(socket), func() {
		stop()
		<-done
		_ = os.RemoveAll(dir)
	}, nil
}

func (p *InProcess) Wait(ctx context.Context, attempt string) error {
	p.mu.Lock()
	ch := p.done[attempt]
	p.mu.Unlock()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stop cancels the worker's context, as a pod's worker is sent SIGTERM.
func (p *InProcess) Stop(_ context.Context, attempt string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if stop := p.stop[attempt]; stop != nil {
		stop()
	}
	return nil
}

func (p *InProcess) Cleanup(_ context.Context, attempt string) {
	p.mu.Lock()
	delete(p.done, attempt)
	p.mu.Unlock()
}

// NewLocalCA is newLocalCA, for this package's tests that drive it from outside it.
func NewLocalCA(trustDomain string) (*localCA, error) { return newLocalCA(trustDomain) }

// localCA issues SPIFFE identities as a cluster's issuer would, so a worker's result is verified the
// one way it is in production.
type localCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// newLocalCA makes a CA for a trust domain.
func newLocalCA(trustDomain string) (*localCA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: trustDomain + " workload CA"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(365 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &localCA{cert: cert, key: key}, nil
}

// Pool is the CA as verification roots.
func (ca *localCA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.cert)
	return p
}

// Issue makes an identity naming id, valid for ttl.
func (ca *localCA) Issue(id string, ttl time.Duration) (*Identity, error) {
	chain, key, err := ca.certificate(id, ttl, func(*x509.Certificate) {})
	if err != nil {
		return nil, err
	}
	return identityOf(chain, key)
}

// certificate is a chain and its PEM key naming id, valid for ttl, shaped by shape before it is signed.
func (ca *localCA) certificate(id string, ttl time.Duration, shape func(*x509.Certificate)) ([]byte, []byte, error) {
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "spiffe" {
		return nil, nil, fmt.Errorf("%q is not a SPIFFE ID", id)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{SerialNumber: serial(), URIs: []*url.URL{u},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(ttl),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	shape(template)
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		return nil, nil, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}), nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return n
}
