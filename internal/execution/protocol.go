// Package execution runs a batch's fetch and CodeQL work in a worker that holds no store, under a
// signed task grant, and accepts what it returns only as signed by the identity the grant named.
//
// The coordinator signs a TaskGrant carrying the task itself, so a worker acts only on bytes the
// decision point signed. The worker signs a ResultAttestation with its SPIFFE identity's key over
// every output's digest, and uploads it last; the coordinator verifies the identity against its
// roots, the grant against this attempt, and every output's bytes before anything is ingested.

package execution

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/regular"
	"github.com/advanced-security/codeql-abom/internal/runner"
)

// attemptsPrefix is where every attempt's objects live, under its pool's name, so the object store's
// credentials can confine a pool's workers to their own attempts.
const attemptsPrefix = "attempts/"

// keptPrefix is where the coordinator keeps what outlives an attempt, out of reach of the lifecycle rule
// that expires attemptsPrefix.
const keptPrefix = "sarif/"

// ObjectStore holds an attempt's outputs: immutable once written, and never the database.
type ObjectStore interface {
	Put(ctx context.Context, key string, body []byte) error
	// Get reads what is at key, refusing it with errTooLarge past limit, which is never more than
	// maxObject, and answering errNotFound where nothing is written yet.
	Get(ctx context.Context, key string, limit int64) ([]byte, error)
	// Delete removes keys, which only the coordinator does, once nothing reads them again.
	Delete(ctx context.Context, keys []string) error
}

var (
	// errNotFound is a key nothing has written yet: a report a worker has not got to, as against one the
	// store could not read.
	errNotFound = errors.New("nothing is written there yet")
	// errTooLarge is an object longer than its reader takes, which reading again will not change.
	errTooLarge = errors.New("it is longer than may be read")
	// errStopped is a worker that stopped when asked to, rather than finishing or failing.
	errStopped = errors.New("the worker was stopped")
)

// Grant is what a TaskGrant binds: one attempt, its pool and identity, the task, where its outputs
// go, and until when.
type Grant struct {
	Attempt  string            `json:"attempt"`
	Pool     string            `json:"pool"`
	Identity string            `json:"identity"`
	Prefix   string            `json:"prefix"`
	Task     expand.RemoteTask `json:"task"`
	// Test is a query's tests to run instead of an analysis.
	Test *TestTask `json:"test,omitempty"`
	// Session is an authoring session to run instead of either.
	Session *SessionTask `json:"session,omitempty"`
	// PackSHA256 binds the operator's pack an analysis's PackFindings run from.
	PackSHA256 string `json:"packSha256,omitempty"`
	// AttemptKey is the public half of the key this attempt alone signs with, as PEM.
	AttemptKey string `json:"attemptKey"`
	IssuedAt   string `json:"issuedAt"`
	NotAfter   string `json:"notAfter"`
}

// TestTask is a query's own tests to run in a worker: the operator's pack, bound by its digest,
// and the test directories within it.
type TestTask struct {
	PackSHA256 string `json:"packSha256"`
	// Tests are slash paths relative to the pack's root.
	Tests []string `json:"tests"`
}

// Output is one file a worker returns, by its name under the attempt.
type Output struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	QueryID string `json:"queryId,omitempty"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

// The kinds of output.
const (
	KindEdges = "edges"
	KindExtra = "extra"
	KindSarif = "sarif"
	KindLock  = "lock"
	// What a test run leaves: its result, each .actual and each test's database.
	KindTestResult   = "test-result"
	KindActual       = "actual"
	KindTestDatabase = "test-database"
	// What only a session leaves: its manifest, and each file it changed.
	KindManifest = "session-manifest"
	KindFile     = "file"
)

// The names of the outputs an attempt leaves one of.
const (
	sarifName      = "findings.sarif"
	testResultName = "test/result.json"
	manifestName   = "session/manifest.json"
)

// pathNames are how an output naming a path in the pack is named, by its kind: the path between a
// prefix and a suffix.
var pathNames = map[string]struct{ prefix, suffix string }{
	KindActual:       {"actual/", ""},
	KindTestDatabase: {"database/", ".tgz"},
	KindFile:         {"files/", ""},
}

// pathName is the name of an output of kind holding the slash path rel.
func pathName(kind, rel string) string {
	n := pathNames[kind]
	return n.prefix + rel + n.suffix
}

// pathIn is the plain slash path in the pack an output names, if its kind names one and its name does.
func pathIn(o Output) (string, bool) {
	n, ok := pathNames[o.Kind]
	if !ok {
		return "", false
	}
	rel, ok := strings.CutPrefix(o.Name, n.prefix)
	if !ok {
		return "", false
	}
	rel, ok = strings.CutSuffix(rel, n.suffix)
	return rel, ok && regular.Plain(rel)
}

// What a test run leaves directly beside a test: its output, and its database.
const (
	actualSuffix   = ".actual"
	databaseSuffix = ".testproj"
)

// leftBeside is whether rel is what a test run leaves directly in one of dirs, as an output of kind
// holds it: an .actual, or a database.
func leftBeside(kind, rel string, dirs ...string) bool {
	suffix := map[string]string{KindActual: actualSuffix, KindTestDatabase: databaseSuffix}[kind]
	name := path.Base(rel)
	return suffix != "" && regular.Plain(rel) && strings.HasSuffix(name, suffix) && name != suffix &&
		slices.Contains(dirs, path.Dir(rel))
}

// Failure is why a worker produced nothing, in the class the coordinator settles it by.
type Failure struct {
	Kind   string `json:"kind"`
	Why    string `json:"why"`
	Ref    string `json:"ref,omitempty"`
	Commit string `json:"commit,omitempty"`
}

// The classes of failure.
const (
	FailedNothing     = "nothing"
	FailedUnavailable = "unavailable"
	FailedNoSource    = "no-source"
	FailedRetryable   = "retryable"
	// FailedCredential is git refusing the token the attempt was lent: retried, with another.
	FailedCredential = "credential"
)

// Result is what a ResultAttestation binds.
type Result struct {
	Attempt  string   `json:"attempt"`
	Grant    string   `json:"grant"`
	Identity string   `json:"identity"`
	Chain    string   `json:"chain"`
	Commit   string   `json:"commit,omitempty"`
	Ref      string   `json:"ref,omitempty"`
	Digest   string   `json:"digest,omitempty"`
	Outputs  []Output `json:"outputs"`
	Failure  *Failure `json:"failure,omitempty"`
	// Cost is what the attempt spent, as its worker measured it.
	Cost *Cost `json:"cost,omitempty"`
	// Stages are where the attempt's time went, as its worker timed it, in the order each ended.
	Stages []Timing `json:"stages,omitempty"`
}

// Timing is one stage of an attempt, as the worker that ran it timed it.
type Timing struct {
	Stage   string    `json:"stage"`
	Started time.Time `json:"started"`
	Seconds float64   `json:"seconds"`
	// CPUSeconds is the CPU the worker's container spent in the stage; nil is unmeasured.
	CPUSeconds *float64 `json:"cpuSeconds,omitempty"`
}

// Receipt is the coordinator's word on one attempt's result: accepted for ingestion, as verified, or
// refused and why. Signed and logged after the grant it answers, refusals as much as acceptances.
type Receipt struct {
	Attempt string `json:"attempt"`
	Grant   string `json:"grant"`
	// Attestation is the sha256 of the signed result, empty when there was none to read.
	Attestation string `json:"attestation"`
	Repository  string `json:"repository,omitempty"`
	// Tests are the test directories a test attempt ran, comma-separated.
	Tests string `json:"tests,omitempty"`
	// Session is the authoring session a session attempt ran.
	Session int64  `json:"session,omitempty"`
	Commit  string `json:"commit,omitempty"`
	Verdict string `json:"verdict"`
	// Outcome is the failure the worker reported, for a result that verified and analyzed nothing.
	Outcome string `json:"outcome,omitempty"`
	// Reason is why a result was refused, or why its worker failed, clipped to maxReason.
	Reason string `json:"reason,omitempty"`
	At     string `json:"at"`
}

// maxReason bounds each of a worker's words a receipt records, and its reason: the ledger keeps every
// receipt.
const maxReason = 1 << 10

// Receipt verdicts.
const (
	ReceiptAccepted = "accepted"
	ReceiptRefused  = "refused"
)

func attestationKey(prefix, attempt string) string { return prefix + attempt + "/attestation.json" }

// grantKey is where the coordinator keeps the grant it signed for an attempt, which a coordinator
// started since reads its attempt's key from, by the digest it kept.
func grantKey(prefix, attempt string) string { return prefix + attempt + "/grant.json" }

func outputKey(prefix, attempt, name string) string { return prefix + attempt + "/out/" + name }

// snapshotKey is where a session's snapshot of the store is handed over.
func snapshotKey(prefix, attempt string) string { return prefix + attempt + "/in/snapshot.json" }

// databaseKey is where a draft's database is handed over, by the digest of its archive.
func databaseKey(prefix, attempt, sum string) string {
	return prefix + attempt + "/in/databases/" + sum + ".tgz"
}

// reportKey is where a session's report seq is written: each report once, under its own name.
func reportKey(prefix, attempt string, seq int64) string {
	return fmt.Sprintf("%s%s/reports/%08d.json", prefix, attempt, seq)
}

// packKey is where a pack is read from, by its digest: every attempt granted the same pack reads one copy.
func packKey(prefix, sha256 string) string { return prefix + "packs/" + sha256 + ".tgz" }

func classify(err error) *Failure {
	var nothing *expand.NothingToAnalyze
	switch {
	case errors.Is(err, ErrLentTokenRefused):
		return &Failure{Kind: FailedCredential, Why: err.Error()}
	case errors.As(err, &nothing):
		return &Failure{Kind: FailedNothing, Why: nothing.Why, Ref: nothing.Tree.Ref, Commit: nothing.Tree.SHA}
	case expand.IsUnavailable(err):
		return &Failure{Kind: FailedUnavailable, Why: err.Error()}
	case runner.IsNoSourceCode(err):
		return &Failure{Kind: FailedNoSource, Why: err.Error()}
	}
	return &Failure{Kind: FailedRetryable, Why: err.Error()}
}

// failureError is classify's inverse: the failure as the worker met it, in its class and with its
// own text, which is the reason the coordinator records.
func failureError(f *Failure) error {
	switch f.Kind {
	case FailedNothing:
		return &expand.NothingToAnalyze{Tree: expand.Tree{Ref: f.Ref, SHA: f.Commit}, Why: f.Why}
	case FailedUnavailable:
		return failed{f.Why, expand.ErrUnavailable}
	case FailedNoSource:
		return failed{f.Why, runner.ErrNoSourceCode}
	}
	return errors.New(f.Why)
}

// failed is a failure's own text, still the error it was raised as.
type failed struct {
	why string
	is  error
}

func (e failed) Error() string { return e.why }
func (e failed) Unwrap() error { return e.is }

// TokenSecret is the key a lent read token travels under in Launch.Secrets, and the environment
// variable the worker reads it from.
const TokenSecret = "GITHUB_TOKEN"

// Launch is one attempt to start: its grant, and the secrets its worker may hold.
type Launch struct {
	Attempt string
	Grant   authz.Envelope
	Secrets map[string]string
	// Sealed is a session whose agent is offered ABOM's tools and nothing else, a draft's: its agent
	// reads the pack and writes nowhere the worker reads.
	Sealed bool
	// Egress, where set, is the listener the attempt's pod reaches out through in place of its pool's.
	Egress Egress
}

// Egress is the one listener of the egress proxy a session's pod is pinned to, and what its agent
// trusts there.
type Egress struct {
	// Proxy is the listener's URL by address: a session's pod has no DNS to find a Service by.
	Proxy string
	// Authorities are the certificates, as PEM, of the authorities the listener signs what it reads
	// with: its current and its next.
	Authorities []byte
}

// Launcher starts a worker for an attempt and says when it has finished. Stop asks the worker to stop,
// giving it time to report what it did; Wait then answers errStopped once it has.
type Launcher interface {
	Start(ctx context.Context, l Launch) error
	Wait(ctx context.Context, attempt string) error
	Stop(ctx context.Context, attempt string) error
	Cleanup(ctx context.Context, attempt string)
}

// AnalyzeFunc is the analysis a worker runs: expand.Expander.AnalyzeTask in production.
type AnalyzeFunc func(ctx context.Context, t expand.RemoteTask, dir string) (expand.RemoteOutput, error)

// TestFunc runs tests in a pack unpacked at root, as runner.Runner.RunTests does.
type TestFunc func(ctx context.Context, root string, tests []string) (runner.TestResult, error)

// RepositoryTokens lends a worker a read of the one repository it analyzes, or nothing where there is
// nothing to lend for it. Reject drops a token git refused, so it is never lent again.
type RepositoryTokens interface {
	RepositoryToken(ctx context.Context, owner, repo string) (string, error)
	Reject(token string) bool
}

// ErrLentTokenRefused is git refusing the read token an attempt was lent, as it does one that expired
// while the Job waited for a node: no answer about the repository.
var ErrLentTokenRefused = errors.New("the read token this attempt was lent was refused")

// digest is how every byte string here is named: the hex of its SHA-256.
func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func newAttempt() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
