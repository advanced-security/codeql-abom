package execution

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
)

// Identity is a worker's SPIFFE X.509 identity: the ID its certificate names, the chain that vouches
// for it, and the key that signs what it returns.
type Identity struct {
	*authz.ECDSAKey
	ID    string
	chain []byte
}

// The prefixes an identity's and an attempt's key names carry in a signature.
const (
	identityKeyPrefix = "x509:"
	attemptKeyPrefix  = "attempt:"
)

// The files csi-driver-spiffe writes into a pod.
const (
	svidCert = "tls.crt"
	svidKey  = "tls.key"
)

// LoadSVID reads the identity csi-driver-spiffe mounted in dir.
func LoadSVID(dir string) (*Identity, error) {
	chain, err := os.ReadFile(filepath.Join(dir, svidCert))
	if err != nil {
		return nil, fmt.Errorf("reading the workload certificate: %w", err)
	}
	key, err := os.ReadFile(filepath.Join(dir, svidKey))
	if err != nil {
		return nil, fmt.Errorf("reading the workload key: %w", err)
	}
	return identityOf(chain, key)
}

// identityOf is the identity chain names, signing with the private key keyPEM.
func identityOf(chain, keyPEM []byte) (*Identity, error) {
	key, err := authz.ReadECDSAKey(identityKeyPrefix, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("reading the workload key: %w", err)
	}
	block, _ := pem.Decode(chain)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("the certificate chain holds no certificate")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	id, err := spiffeID(leaf)
	if err != nil {
		return nil, err
	}
	return &Identity{ECDSAKey: key, ID: id, chain: chain}, nil
}

// ChainPEM is the certificate chain, leaf first.
func (i *Identity) ChainPEM() string { return string(i.chain) }

// spiffeID is the one URI an X.509-SVID names, which SPIFFE requires be exactly one.
func spiffeID(cert *x509.Certificate) (string, error) {
	if len(cert.URIs) != 1 || cert.URIs[0].Scheme != "spiffe" {
		return "", fmt.Errorf("the certificate names %d URIs; an identity's names one SPIFFE ID", len(cert.URIs))
	}
	return cert.URIs[0].String(), nil
}

// verifyChain checks a chain against roots at a time and returns the SPIFFE ID and key its leaf
// vouches for: a workload's certificate for client authentication, never a CA's.
func verifyChain(chainPEM string, roots *x509.CertPool, at time.Time) (string, *ecdsa.PublicKey, error) {
	rest := []byte(chainPEM)
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return "", nil, err
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return "", nil, errors.New("no certificate")
	}
	leaf := certs[0]
	if leaf.IsCA {
		return "", nil, errors.New("the signer's certificate is a CA's, not a workload's")
	}
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: at,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return "", nil, fmt.Errorf("the signer's certificate does not chain to a trusted root: %w", err)
	}
	id, err := spiffeID(leaf)
	if err != nil {
		return "", nil, err
	}
	key, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return "", nil, errors.New("the signer's key is not ECDSA")
	}
	return id, key, nil
}

// AttemptKeySecret is the key an attempt's own signing key travels under in Launch.Secrets, and the
// environment variable its worker reads it from.
const AttemptKeySecret = "ABOM_ATTEMPT_KEY"

// ParseAttemptKey reads the key one attempt signs with beside its pool's identity, as its attestor is
// lent it. Every worker of a pool holds the pool's identity, and only this attempt's pod holds this
// key, which its grant names: what both sign is this attempt's.
func ParseAttemptKey(text string) (*authz.ECDSAKey, error) {
	return authz.ReadECDSAKey(attemptKeyPrefix, []byte(text))
}
