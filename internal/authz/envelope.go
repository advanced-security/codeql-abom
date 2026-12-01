// Package authz decides, signs and verifies every permission ABOM acts on.
//
// A permission is decided once, by the decision point, and carried as a signed assertion: a DSSE
// envelope holding an in-toto Statement, the format GitHub's own attestations use. A consumer acts
// on a permission only after verifying the assertion behind it against the trust bundle, so the
// check happens where the permission is used rather than where a row was written. Every assertion
// is appended to a hash-chained log that `codeql-abom audit verify` re-checks offline.
package authz

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// StatementType and PayloadType are in-toto's, so existing tooling reads what ABOM signs.
const (
	StatementType = "https://in-toto.io/Statement/v1"
	PayloadType   = "application/vnd.in-toto+json"
)

// The predicates ABOM signs, one type per kind of assertion.
const (
	predicateBase              = "https://github.com/advanced-security/codeql-abom/authz/"
	PredicateDecision          = predicateBase + "Decision/v1"
	PredicateTaskGrant         = predicateBase + "TaskGrant/v1"
	PredicateResultAttestation = predicateBase + "ResultAttestation/v1"
	PredicateIngestionReceipt  = predicateBase + "IngestionReceipt/v1"
	PredicateSessionReport     = predicateBase + "SessionReport/v1"
	PredicateCheckpoint        = predicateBase + "Checkpoint/v1"
)

// Subject is what a statement is about, by name and digest.
type Subject struct {
	Name   string            `json:"name"`
	Digest map[string]string `json:"digest"`
}

// Statement is an in-toto Statement v1.
type Statement struct {
	Type          string          `json:"_type"`
	Subject       []Subject       `json:"subject"`
	PredicateType string          `json:"predicateType"`
	Predicate     json.RawMessage `json:"predicate"`
}

// Signature is one DSSE signature: the key that made it and the ASN.1 ECDSA signature, base64.
type Signature struct {
	KeyID string `json:"keyid"`
	Sig   string `json:"sig"`
}

// Envelope is a DSSE envelope.
type Envelope struct {
	PayloadType string      `json:"payloadType"`
	Payload     string      `json:"payload"`
	Signatures  []Signature `json:"signatures"`
}

// pae is DSSE's pre-authentication encoding, the bytes a signature is over.
func pae(payloadType string, payload []byte) []byte {
	return []byte("DSSEv1 " + strconv.Itoa(len(payloadType)) + " " + payloadType + " " +
		strconv.Itoa(len(payload)) + " " + string(payload))
}

// Digest identifies an assertion: the SHA-256 of its payload. Signatures are left out because an
// ECDSA signature differs on every signing of the same statement.
func (e Envelope) Digest() (string, error) {
	payload, err := base64.StdEncoding.DecodeString(e.Payload)
	if err != nil {
		return "", fmt.Errorf("authz: the envelope's payload is not base64: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// SealBy signs a statement into an envelope with every one of signers, in order, so it verifies as
// signed by each.
func SealBy(ctx context.Context, st Statement, signers ...Signer) (Envelope, error) {
	if len(signers) == 0 {
		return Envelope{}, errors.New("authz: a statement is sealed by at least one signer")
	}
	st.Type = StatementType
	payload, err := json.Marshal(st)
	if err != nil {
		return Envelope{}, fmt.Errorf("authz: encoding a statement: %w", err)
	}
	env := Envelope{PayloadType: PayloadType, Payload: base64.StdEncoding.EncodeToString(payload)}
	for _, s := range signers {
		sig, err := s.Sign(ctx, pae(PayloadType, payload))
		if err != nil {
			return Envelope{}, fmt.Errorf("authz: signing a statement: %w", err)
		}
		env.Signatures = append(env.Signatures, Signature{KeyID: s.KeyID(), Sig: base64.StdEncoding.EncodeToString(sig)})
	}
	return env, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Unverified is the statement e carries, read without checking a signature: what it claims, to choose
// the key that verifies it, or for an index that may only narrow what is honored.
func (e Envelope) Unverified() (Statement, error) {
	payload, err := base64.StdEncoding.DecodeString(e.Payload)
	if err != nil {
		return Statement{}, fmt.Errorf("authz: the payload is not base64: %w", err)
	}
	var st Statement
	if err := json.Unmarshal(payload, &st); err != nil {
		return Statement{}, fmt.Errorf("authz: the payload is not a statement: %w", err)
	}
	return st, nil
}

// OpenBy verifies an envelope as signed by every one of keys, as SealBy signs one.
func OpenBy(e Envelope, keys ...*ecdsa.PublicKey) (Statement, error) {
	if len(keys) == 0 {
		return Statement{}, errors.New("authz: an envelope is opened by at least one key")
	}
	var st Statement
	for i, key := range keys {
		var err error
		st, _, err = open(e, func(string) (*ecdsa.PublicKey, bool) { return key, true },
			fmt.Sprintf("no signature verifies with key %d of %d", i+1, len(keys)))
		if err != nil {
			return Statement{}, err
		}
	}
	return st, nil
}

// Predicate is a statement's predicate, refused unless the statement is of predicateType.
func Predicate[T any](st Statement, predicateType string) (T, error) {
	var p T
	if st.PredicateType != predicateType {
		return p, fmt.Errorf("authz: it is a %s, not a %s", st.PredicateType, predicateType)
	}
	if err := json.Unmarshal(st.Predicate, &p); err != nil {
		return p, fmt.Errorf("authz: reading a %s: %w", predicateType, err)
	}
	return p, nil
}
