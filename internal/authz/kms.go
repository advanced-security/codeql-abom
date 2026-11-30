package authz

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

// KMSKeyEnv names the AWS KMS key decisions are signed with; unset signs with the local key.
const KMSKeyEnv = "ABOM_AUTHZ_KMS_KEY"

// KeyDirEnv names the decision key directory for every command that does not name one, which a
// PostgreSQL database needs: it has no directory beside it to default to.
const KeyDirEnv = "ABOM_AUTHZ_DIR"

// kmsClient is the part of AWS KMS a signer uses.
type kmsClient interface {
	GetPublicKey(ctx context.Context, in *kms.GetPublicKeyInput, opts ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error)
	Sign(ctx context.Context, in *kms.SignInput, opts ...func(*kms.Options)) (*kms.SignOutput, error)
}

// KMSSigner signs with an ECDSA P-256 key that never leaves AWS KMS.
type KMSSigner struct {
	client kmsClient
	key    string
	id     string
}

func (s *KMSSigner) KeyID() string { return s.id }

// Sign has KMS sign the message's SHA-256, which answers ASN.1 DER as a local key does.
func (s *KMSSigner) Sign(ctx context.Context, message []byte) ([]byte, error) {
	digest := sha256.Sum256(message)
	out, err := s.client.Sign(ctx, &kms.SignInput{KeyId: aws.String(s.key), Message: digest[:],
		MessageType: types.MessageTypeDigest, SigningAlgorithm: types.SigningAlgorithmSpecEcdsaSha256})
	if err != nil {
		return nil, fmt.Errorf("authz: signing with %s: %w", s.key, err)
	}
	return out.Signature, nil
}

// RotationOverlap is how long a retired key stays trusted for what is presented now, such as an
// envelope it signed before it retired; what the log holds is trusted by position however long ago
// it retired.
const RotationOverlap = 7 * 24 * time.Hour

// OpenKMS opens a KMS key for signing decisions and names it in the bundle in dir. Every other key
// still deciding is retired at the log's head, trusted for RotationOverlap as a rotation leaves one,
// and the KMS key checkpoints that head; the local key file is deleted, so nothing left on a disk
// keeps deciding beside the service. A KMS key once retired is refused rather than taken back.
func OpenKMS(ctx context.Context, client kmsClient, key, dir string, ledger Ledger, now time.Time) (*KMSSigner, error) {
	out, err := client.GetPublicKey(ctx, &kms.GetPublicKeyInput{KeyId: aws.String(key)})
	if err != nil {
		return nil, fmt.Errorf("authz: reading the public key of %s: %w", key, err)
	}
	public, err := signingKey(key, out)
	if err != nil {
		return nil, err
	}
	id, err := keyID(public)
	if err != nil {
		return nil, err
	}
	b, err := bundleIn(dir)
	if err != nil {
		return nil, err
	}
	signer := &KMSSigner{client: client, key: key, id: id}
	at := now.UTC().Format(time.RFC3339Nano)
	head, err := headSeq(ledger)
	if err != nil {
		return nil, err
	}
	named, retired := false, false
	for i := range b.Keys {
		switch {
		case b.Keys[i].KeyID == id && b.Keys[i].NotAfter != "":
			return nil, fmt.Errorf("authz: %s was retired, and is trusted until %s for what it signed; name a key "+
				"that has not been", key, b.Keys[i].NotAfter)
		case b.Keys[i].KeyID == id:
			named = true
		case b.Keys[i].NotAfter == "":
			b.Keys[i].NotAfter = now.Add(RotationOverlap).UTC().Format(time.RFC3339Nano)
			b.Keys[i].LastSeq, retired = head, true
		}
	}
	if !named {
		b.Keys = append(b.Keys, TrustedKey{KeyID: id, Origin: originKMSPrefix + key, PublicKey: publicPEM(out.PublicKey),
			NotBefore: at})
	}
	if !named || retired {
		if err := writeBundle(dir, b); err != nil {
			return nil, err
		}
	}
	if err := os.Remove(filepath.Join(dir, keyFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("authz: deleting the retired local key: %w", err)
	}
	if retired {
		if err := pin(signer, ledger, now); err != nil {
			return nil, err
		}
	}
	return signer, nil
}

// signingKey is the public half of what KMS answered for key, once it is an ECDSA P-256 key that signs.
func signingKey(key string, out *kms.GetPublicKeyOutput) (*ecdsa.PublicKey, error) {
	if out.KeySpec != types.KeySpecEccNistP256 || out.KeyUsage != types.KeyUsageTypeSignVerify {
		return nil, fmt.Errorf("authz: %s is a %s key for %s; decisions need an ECC_NIST_P256 key for SIGN_VERIFY",
			key, out.KeySpec, out.KeyUsage)
	}
	public, err := parsePublicKey(out.PublicKey)
	if err != nil || public.Curve != elliptic.P256() {
		return nil, fmt.Errorf("authz: %s did not answer an ECDSA P-256 public key", key)
	}
	return public, nil
}

// OpenSigner opens the key decisions are signed with: the KMS key KMSKeyEnv names, read with the
// AWS SDK's own credential chain, or else the local key in dir.
func OpenSigner(ctx context.Context, dir string, ledger Ledger, now time.Time) (Signer, error) {
	key := os.Getenv(KMSKeyEnv)
	if key == "" {
		if err := refuseAKeyBesideAWrittenLog(dir, ledger); err != nil {
			return nil, err
		}
		return OpenLocal(dir, now)
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("authz: configuring AWS for %s: %w", key, err)
	}
	return OpenKMS(ctx, kms.NewFromConfig(cfg), key, dir, ledger, now)
}

// refuseAKeyBesideAWrittenLog refuses to make a key in a directory holding neither key nor bundle for
// a log that already holds decisions: what it signed would verify against no bundle the log's own
// keys are in, and the log is append-only.
func refuseAKeyBesideAWrittenLog(dir string, ledger Ledger) error {
	for _, name := range []string{keyFile, BundleFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	if _, written, err := ledger.Head(); err != nil || !written {
		return err
	}
	return fmt.Errorf("authz: %s holds no decision key, and this database's decisions were signed with one "+
		"kept elsewhere; name that directory with %s, which every command reads", dir, KeyDirEnv)
}
