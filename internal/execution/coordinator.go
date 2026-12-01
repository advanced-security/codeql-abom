package execution

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/advanced-security/codeql-abom/internal/audit"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/regular"
	"github.com/advanced-security/codeql-abom/internal/runner"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// Runner is the coordinator's half: expand.RemoteRunner over a Launcher.
type Runner struct {
	Point   *authz.Point
	Objects ObjectStore
	Launch  Launcher
	// Roots verify a worker's identity; Identity is the one this pool's workers run as.
	Roots    *x509.CertPool
	Pool     string
	Identity string
	// Tokens lends a worker a read token for the repository it analyzes; nil lends none.
	Tokens RepositoryTokens
	// PackRoot is where the operator's pack is, whose queries travel with it; nil has none.
	PackRoot func() string
	// Packages is the package cache of the image workers run, which holds every dependency a worker
	// resolves, since it installs none; empty checks nothing.
	Packages string
	Timeout  time.Duration
	// ReportPoll is how often a session's reports are read while its worker runs; zero is every two seconds.
	ReportPoll time.Duration
	// ReportBudget bounds the bytes of reports one session may make, each of which the store keeps; zero is 256 MB.
	ReportBudget int64
	// Costs keeps what each attempt cost; nil keeps nothing.
	Costs *Costs

	// handed are the packs already put where workers read them, by digest, and when each was put.
	mu     sync.Mutex
	handed map[string]time.Time
	// now is the clock what is handed over is dated by; nil is the wall clock.
	now func() time.Time
}

// packRewrite is how long a pack handed over is named in grants before it is written again. Packs sit
// under attempts/, which a store's lifecycle expires a day or more after an object was written, a day
// being the least S3 allows; written again at half that, every pack a grant names has half a day left.
const packRewrite = 12 * time.Hour

var _ expand.RemoteRunner = (*Runner)(nil)

// Run grants one attempt, launches its worker, waits, and accepts the result only as signed by the
// pool's identity for this grant, with every output's bytes as signed.
func (r *Runner) Run(ctx context.Context, t expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
	began := time.Now()
	g, key, err := r.newGrant()
	if err != nil {
		return expand.RemoteOutput{}, err
	}
	if g.Task, g.PackSHA256, err = r.withPack(ctx, t); err != nil {
		return expand.RemoteOutput{}, err
	}
	secrets := map[string]string{AttemptKeySecret: key}
	// A read the App lends nothing for is anonymous, so a refusal may be a private repository the App
	// cannot see, and is explained as one read here would be.
	uninstalled := false
	if r.Tokens != nil {
		token, err := r.Tokens.RepositoryToken(ctx, t.Owner, t.Repo)
		if err != nil {
			return expand.RemoteOutput{}, fmt.Errorf("lending a read token for %s/%s: %w", t.Owner, t.Repo, err)
		}
		if token != "" {
			secrets[TokenSecret] = token
		}
		uninstalled = token == ""
	}
	what := t.Owner + "/" + t.Repo
	grantDigest, err := r.execute(ctx, g, secrets, what, began)
	if err != nil {
		return expand.RemoteOutput{}, err
	}
	var out expand.RemoteOutput
	var sarif []byte
	landed, err := r.settle(ctx, Receipt{Attempt: g.Attempt, Grant: grantDigest, Repository: what}, what,
		func(a accepted) (err error) {
			out, sarif, err = r.materialize(ctx, g.Attempt, a.Result, dir)
			return err
		})
	if f := landed.Failure; f != nil && f.Kind == FailedCredential && secrets[TokenSecret] != "" {
		// Never lent again: the next attempt is lent another, as a read here asks for another.
		r.Tokens.Reject(secrets[TokenSecret])
	}
	if err != nil && uninstalled {
		return expand.RemoteOutput{}, expand.Uninstalled(err, t.Owner)
	}
	if err != nil {
		return expand.RemoteOutput{}, err
	}
	if out.SarifPath != "" {
		if out.Kept, err = r.keep(ctx, g.Attempt, sarif, landed.signed); err != nil {
			return expand.RemoteOutput{}, fmt.Errorf("keeping the findings of %s: %w", what, err)
		}
	}
	r.clear(ctx, g.Attempt, landed.Result)
	return out, nil
}

// keep puts what outlives a landed attempt, its SARIF and the attestation that signed it, each as it
// verified and under a name of the coordinator's, where the lifecycle that expires attempts does not reach.
func (r *Runner) keep(ctx context.Context, attempt string, sarif, signed []byte) ([]store.KeptObject, error) {
	var kept []store.KeptObject
	for _, k := range []struct {
		name string
		body []byte
	}{{sarifName, sarif}, {"attestation.json", signed}} {
		key := keptPrefix + r.Pool + "/" + attempt + "/" + k.name
		if err := r.objects().Put(ctx, key, k.body); err != nil {
			return nil, err
		}
		kept = append(kept, store.KeptObject{Name: k.name, Key: key, SHA256: digest(k.body), Bytes: int64(len(k.body))})
	}
	return kept, nil
}

// clear removes what a landed attempt left, and inputs it was handed: nothing reads them again, and
// what fails to go expires with the attempts.
func (r *Runner) clear(ctx context.Context, attempt string, landed Result, inputs ...string) {
	keys := append([]string{grantKey(r.prefix(), attempt), attestationKey(r.prefix(), attempt)}, inputs...)
	for _, o := range landed.Outputs {
		keys = append(keys, outputKey(r.prefix(), attempt, o.Name))
	}
	_ = r.Objects.Delete(ctx, keys)
}

// RunTests runs tests of the pack under root in a worker of this pool, and writes back what the
// run left beside them while they are still as the grant bound them. It is runner.Runner.RunTests
// across the boundary: dirs are inside root.
func (r *Runner) RunTests(ctx context.Context, root string, dirs []string) (runner.TestResult, error) {
	began := time.Now()
	var tests []string
	for _, d := range dirs {
		rel, err := filepath.Rel(root, d)
		if err != nil || !regular.Plain(filepath.ToSlash(rel)) {
			return runner.TestResult{}, fmt.Errorf("test %s is not inside the pack at %s", d, root)
		}
		tests = append(tests, filepath.ToSlash(rel))
	}
	g, key, err := r.newGrant()
	if err != nil {
		return runner.TestResult{}, err
	}
	pack, bundle, err := r.handOverBundle(ctx, root)
	if err != nil {
		return runner.TestResult{}, err
	}
	g.Test = &TestTask{PackSHA256: pack, Tests: tests}
	what := strings.Join(tests, ",")
	grantDigest, err := r.execute(ctx, g, map[string]string{AttemptKeySecret: key}, what, began)
	if err != nil {
		return runner.TestResult{}, err
	}
	var result runner.TestResult
	landed, err := r.settle(ctx, Receipt{Attempt: g.Attempt, Grant: grantDigest, Tests: what}, what,
		func(a accepted) (err error) {
			result, err = r.landTests(ctx, g.Attempt, a.Result, root, tests, bundle)
			return err
		})
	if err != nil {
		return runner.TestResult{}, err
	}
	r.clear(ctx, g.Attempt, landed.Result)
	return result, nil
}

// accepted is a result that verified, the attestation that signed it, and the bytes its outputs come to.
type accepted struct {
	Result
	signed []byte
	size   int64
}

// settle accepts an attempt's result and lands it, signing a receipt whatever happens: refused with
// the reason, or accepted with the worker's own failure or with what landed.
func (r *Runner) settle(ctx context.Context, receipt Receipt, what string, land func(accepted) error) (accepted, error) {
	receipt.Verdict = ReceiptRefused
	refuse := func(err error) error {
		receipt.Reason = audit.Clip(err.Error(), maxReason)
		return errors.Join(fmt.Errorf("the result of %s: %w", what, err), r.sign(ctx, receipt))
	}
	asked := time.Now()
	a, err := r.accept(ctx, receipt.Attempt, receipt.Grant)
	r.timed(ctx, "verify", asked)
	if a.signed != nil {
		receipt.Attestation = digest(a.signed)
	}
	if err != nil {
		r.Costs.forget(receipt.Attempt)
		return a, refuse(err)
	}
	r.Costs.settle(r.Pool, receipt.Attempt, r.plausible(a.Cost), time.Now())
	r.workerStages(ctx, a.Stages)
	receipt.Commit = a.Commit
	if f := a.Failure; f != nil {
		receipt.Verdict, receipt.Outcome, receipt.Reason = ReceiptAccepted, f.Kind, f.Why
		return a, errors.Join(failureError(f), r.sign(ctx, receipt))
	}
	if err := holding.Acquire(ctx, a.size); err != nil {
		return a, refuse(err)
	}
	defer holding.Release(a.size)
	landing := time.Now()
	err = land(a)
	r.timed(ctx, "fetch", landing)
	if err != nil {
		return a, refuse(err)
	}
	receipt.Verdict = ReceiptAccepted
	// Unrecorded is unaccepted: a result whose receipt cannot be signed is not ingested.
	return a, r.sign(ctx, receipt)
}

func (r *Runner) prefix() string { return attemptsPrefix + r.Pool + "/" }

// newGrant is the grant for a new attempt, naming a key made for it alone, whose private half it answers
// as what the attempt's worker is lent.
func (r *Runner) newGrant() (Grant, string, error) {
	attempt, err := newAttempt()
	if err != nil {
		return Grant{}, "", err
	}
	key, err := authz.NewECDSAKey(attemptKeyPrefix)
	if err != nil {
		return Grant{}, "", fmt.Errorf("making a key for attempt %s: %w", attempt, err)
	}
	private, err := key.PrivatePEM()
	if err != nil {
		return Grant{}, "", err
	}
	now := time.Now()
	return Grant{Attempt: attempt, Pool: r.Pool, Identity: r.Identity, Prefix: r.prefix(), AttemptKey: key.PublicPEM(),
		IssuedAt: now.UTC().Format(time.RFC3339Nano), NotAfter: now.Add(r.Timeout).UTC().Format(time.RFC3339Nano)}, private, nil
}

// withPack moves an analysis's findings queries that live in the operator's pack to paths inside
// it, and hands the pack over, answering its digest; a task with none travels as it is.
func (r *Runner) withPack(ctx context.Context, t expand.RemoteTask) (expand.RemoteTask, string, error) {
	if r.PackRoot == nil || r.PackRoot() == "" {
		return t, "", nil
	}
	root := r.PackRoot()
	var shipped []string
	for _, q := range t.Findings {
		rel, err := filepath.Rel(root, q)
		if err == nil && regular.Plain(filepath.ToSlash(rel)) {
			t.PackFindings = append(t.PackFindings, filepath.ToSlash(rel))
		} else {
			shipped = append(shipped, q)
		}
	}
	if len(t.PackFindings) == 0 {
		return t, "", nil
	}
	t.Findings = shipped
	pack, err := r.handOver(ctx, root)
	return t, pack, err
}

// handOver puts the pack under root where this pool's workers read it, by its digest, answering the
// digest the grant binds it by. A pack handed over within packRewrite is not written again.
func (r *Runner) handOver(ctx context.Context, root string) (string, error) {
	sum, _, err := r.handOverBundle(ctx, root)
	return sum, err
}

// handOverBundle is handOver, answering the bundle handed over too. A pack locking what the workers'
// image does not hold is refused first, since a worker installs nothing and could only fail on it.
func (r *Runner) handOverBundle(ctx context.Context, root string) (string, []byte, error) {
	if r.Packages != "" {
		if err := runner.LocksHeld(root, r.Packages); err != nil {
			return "", nil, err
		}
	}
	body, err := packBundle(root)
	if err != nil {
		return "", nil, fmt.Errorf("bundling the pack: %w", err)
	}
	sum := digest(body)
	now := time.Now()
	if r.now != nil {
		now = r.now()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if put, ok := r.handed[sum]; ok && now.Sub(put) < packRewrite {
		return sum, body, nil
	}
	if err := r.objects().Put(ctx, packKey(r.prefix(), sum), body); err != nil {
		return "", nil, fmt.Errorf("handing over the pack: %w", err)
	}
	if r.handed == nil {
		r.handed = map[string]time.Time{}
	}
	r.handed[sum] = now
	return sum, body, nil
}

// grant signs g and keeps it beside its attempt, answering it and its digest.
func (r *Runner) grant(ctx context.Context, g Grant, what string) (authz.Envelope, string, error) {
	body, err := json.Marshal(g)
	if err != nil {
		return authz.Envelope{}, "", err
	}
	env, grantDigest, err := r.Point.Sign(ctx, authz.Statement{
		Subject:       []authz.Subject{{Name: g.Attempt, Digest: map[string]string{"sha256": digest(body)}}},
		PredicateType: authz.PredicateTaskGrant, Predicate: body})
	if err != nil {
		return authz.Envelope{}, "", fmt.Errorf("granting %s: %w", what, err)
	}
	signed, err := json.Marshal(env)
	if err != nil {
		return authz.Envelope{}, "", err
	}
	if err := r.objects().Put(ctx, grantKey(r.prefix(), g.Attempt), signed); err != nil {
		return authz.Envelope{}, "", fmt.Errorf("keeping the grant for %s: %w", what, err)
	}
	return env, grantDigest, nil
}

// attemptKey is the public half of the key the grant of digest grantDigest names for attempt, read
// from the grant kept beside the attempt. A worker of the pool can write there, so a grant whose digest
// is not grantDigest is refused: the digest is of the very statement the coordinator signed.
func (r *Runner) attemptKey(ctx context.Context, attempt, grantDigest string) (*ecdsa.PublicKey, error) {
	signed, err := r.objects().Get(ctx, grantKey(r.prefix(), attempt), maxSigned)
	if err != nil {
		return nil, fmt.Errorf("reading the grant of attempt %s: %w", attempt, err)
	}
	var env authz.Envelope
	if err := json.Unmarshal(signed, &env); err != nil {
		return nil, fmt.Errorf("the grant of attempt %s is not an envelope: %w", attempt, err)
	}
	if d, err := env.Digest(); err != nil || d != grantDigest {
		return nil, fmt.Errorf("the grant kept beside attempt %s is not the one it was granted", attempt)
	}
	st, err := env.Unverified()
	if err != nil {
		return nil, err
	}
	g, err := authz.Predicate[Grant](st, authz.PredicateTaskGrant)
	if err != nil {
		return nil, err
	}
	key, err := authz.ReadPublicKey([]byte(g.AttemptKey))
	if err != nil {
		return nil, fmt.Errorf("the grant of attempt %s names no attempt key: %w", attempt, err)
	}
	return key, nil
}

// execute starts g's worker with secrets and waits for it, answering the grant's digest. began is when
// the attempt was asked for.
func (r *Runner) execute(ctx context.Context, g Grant, secrets map[string]string, what string, began time.Time) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	defer r.Launch.Cleanup(context.WithoutCancel(ctx), g.Attempt)
	grantDigest, launched, err := r.start(waitCtx, g, Launch{Secrets: secrets}, what, began, nil)
	if err != nil {
		return "", err
	}
	if err = r.Launch.Wait(waitCtx, g.Attempt); err != nil {
		r.failed(ctx, g.Attempt, launched)
		return "", fmt.Errorf("the worker for %s: %w", what, err)
	}
	return grantDigest, nil
}

// start signs g, tells granted its digest, and launches its worker as l says, answering the digest and
// when the worker was launched. began is when the attempt was asked for, which its grant stage is
// timed from.
func (r *Runner) start(ctx context.Context, g Grant, l Launch, what string, began time.Time,
	granted func(digest string) error) (string, time.Time, error) {
	env, grantDigest, err := r.grant(ctx, g, what)
	if err != nil {
		return "", time.Time{}, err
	}
	at := r.timed(ctx, "grant", began)
	if granted != nil {
		if err := granted(grantDigest); err != nil {
			return "", at, err
		}
	}
	l.Attempt, l.Grant = g.Attempt, env
	r.Costs.launch(g.Attempt, time.Now())
	if err := r.Launch.Start(ctx, l); err != nil {
		r.Costs.forget(g.Attempt)
		return "", at, fmt.Errorf("starting the worker for %s: %w", what, err)
	}
	return grantDigest, r.timed(ctx, "launch", at), nil
}

// failed records an attempt whose worker failed without a result: it reports no stages of its own, so
// its wait is its one stage.
func (r *Runner) failed(ctx context.Context, attempt string, launched time.Time) {
	r.timed(ctx, "failed", launched)
	r.Costs.forget(attempt)
}

// timed records that a stage of this pool's attempt ran from start until now, and answers now.
func (r *Runner) timed(ctx context.Context, stage string, start time.Time) time.Time {
	end := time.Now()
	telemetry.Stage(ctx, r.Pool, stage, start, end)
	return end
}

// workerSigns are the stages a worker may report. Any other is dropped, as is a time no attempt could
// have taken: a worker reads what a repository wrote, and what it reports must not be able to name a
// series of its own or bend the ones there are.
var workerSigns = map[string]bool{telemetry.StageUnpack: true, telemetry.StageCheckout: true,
	telemetry.StageDatabase: true, telemetry.StageEvaluate: true, telemetry.StageFindings: true,
	telemetry.StageUpload: true}

// maxWorkerStages bounds how many stages one result may report.
const maxWorkerStages = 32

// workerStages keeps the stages a verified result reports, under this pool.
func (r *Runner) workerStages(ctx context.Context, stages []Timing) {
	for i, s := range stages {
		if i == maxWorkerStages {
			return
		}
		if !workerSigns[s.Stage] || !r.plausibleTime(s.Seconds) {
			continue
		}
		telemetry.Stage(ctx, r.Pool, s.Stage, s.Started, s.Started.Add(time.Duration(s.Seconds*float64(time.Second))))
		if cpu := s.CPUSeconds; cpu != nil && plausibleCPU(*cpu, s.Seconds) {
			telemetry.StageCPU(r.Pool, s.Stage, *cpu)
		}
	}
}

// The largest node a Job runs on, beyond which nothing a worker signs it spent is believed.
const (
	nodeCores  = 256
	nodeMemory = 4 << 40
)

// plausibleTime is whether an attempt could have taken seconds; NaN fails both comparisons.
func (r *Runner) plausibleTime(seconds float64) bool {
	return seconds >= 0 && seconds <= r.Timeout.Seconds()
}

// plausibleCPU is whether what took seconds could have spent cpu, on every core of the largest node.
func plausibleCPU(cpu, seconds float64) bool {
	return cpu >= 0 && cpu <= max(seconds, 1)*nodeCores
}

// plausible is the cost a worker signed, or nothing where no attempt could have spent it.
func (r *Runner) plausible(c *Cost) *Cost {
	if c == nil || !r.plausibleTime(c.WallSeconds) || !plausibleCPU(c.CPUSeconds, c.WallSeconds) ||
		c.PeakRSSBytes < 0 || c.PeakRSSBytes > nodeMemory {
		return nil
	}
	return c
}

func (r *Runner) sign(ctx context.Context, receipt Receipt) error {
	signing := time.Now()
	defer r.timed(ctx, "receipt", signing)
	receipt.At = time.Now().UTC().Format(time.RFC3339Nano)
	body, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	_, _, err = r.Point.Sign(ctx, authz.Statement{
		Subject:       []authz.Subject{{Name: receipt.Attempt, Digest: map[string]string{"sha256": receipt.Grant}}},
		PredicateType: authz.PredicateIngestionReceipt, Predicate: body})
	if err != nil {
		return fmt.Errorf("recording the receipt for %s: %w", cmp.Or(receipt.Repository, receipt.Tests), err)
	}
	return nil
}

// accept verifies an attempt's attestation: chained to the roots, naming the pool's identity, signed
// with that identity's key and the attempt's own, for this attempt's grant, within what may be held,
// and failing, if it does, in a class there is. What the worker says is clipped to what a receipt holds.
func (r *Runner) accept(ctx context.Context, attempt, grantDigest string) (accepted, error) {
	signed, err := r.objects().Get(ctx, attestationKey(r.prefix(), attempt), maxSigned)
	if err != nil {
		return accepted{}, fmt.Errorf("no attestation: %w", err)
	}
	a := accepted{signed: signed}
	own, err := r.attemptKey(ctx, attempt, grantDigest)
	if err != nil {
		return a, err
	}
	result, id, err := opened[Result](r, signed, authz.PredicateResultAttestation, own)
	if err != nil {
		return a, err
	}
	if result.Attempt != attempt || result.Grant != grantDigest || result.Identity != id {
		return a, errors.New("the attestation is for another attempt, grant or identity")
	}
	if a.size, err = result.within(); err != nil {
		return a, err
	}
	if f := result.Failure; f != nil {
		switch f.Kind {
		case FailedNothing, FailedUnavailable, FailedNoSource, FailedRetryable, FailedCredential:
		default:
			return a, fmt.Errorf("the worker failed as %q, which is no class of failure", audit.Clip(f.Kind, 64))
		}
		result.Failure = &Failure{Kind: f.Kind, Why: audit.Clip(f.Why, maxReason), Ref: audit.Clip(f.Ref, maxReason),
			Commit: audit.Clip(f.Commit, maxReason)}
	}
	result.Commit, result.Ref, result.Digest = audit.Clip(result.Commit, maxReason), audit.Clip(result.Ref, maxReason),
		audit.Clip(result.Digest, maxReason)
	a.Result = result
	return a, nil
}

// What a coordinator reads of results, all of which it holds in memory before any of it lands: a
// hostile or broken worker signs for whatever it likes.
const (
	// maxSigned bounds a signed result, which lists its outputs.
	maxSigned = 16 << 20
	// maxOutputs bounds the outputs a result names.
	maxOutputs = 10_000
	// maxHeld bounds the bytes of results held at once, one result's or several settling together,
	// well inside the memory a coordinator is given.
	maxHeld = 1 << 30
)

// holding is what every pool in this process holds of the results it is reading.
var holding = semaphore.NewWeighted(maxHeld)

// within checks what a result names against what may be read of one, before any of it is, answering
// how many bytes its outputs come to.
func (result Result) within() (int64, error) {
	if len(result.Outputs) > maxOutputs {
		return 0, fmt.Errorf("the result names %d outputs, more than %d", len(result.Outputs), maxOutputs)
	}
	var total int64
	for _, o := range result.Outputs {
		if o.Size < 0 || o.Size > maxObject {
			return 0, fmt.Errorf("output %q says it is %d bytes", o.Name, o.Size)
		}
		total += o.Size
	}
	if total > maxHeld {
		return 0, fmt.Errorf("the result's outputs come to %d bytes, more than %d", total, maxHeld)
	}
	return total, nil
}

// opened verifies signed as a statement of predicateType by the pool's identity and by an attempt's
// own key, own: chained to the roots, naming that identity, and signed both with its key and with own.
// It answers the predicate and the identity.
func opened[T any](r *Runner, signed []byte, predicateType string, own *ecdsa.PublicKey) (T, string, error) {
	var none T
	var env authz.Envelope
	if err := json.Unmarshal(signed, &env); err != nil {
		return none, "", fmt.Errorf("it is not an envelope: %w", err)
	}
	claimed, err := env.Unverified()
	if err != nil {
		return none, "", err
	}
	chain, err := authz.Predicate[struct{ Chain string }](claimed, predicateType)
	if err != nil {
		return none, "", err
	}
	id, key, err := verifyChain(chain.Chain, r.Roots, time.Now())
	if err != nil {
		return none, "", err
	}
	if id != r.Identity {
		return none, "", fmt.Errorf("signed by %s, not %s", id, r.Identity)
	}
	st, err := authz.OpenBy(env, key, own)
	if err != nil {
		return none, "", err
	}
	p, err := authz.Predicate[T](st, predicateType)
	return p, id, err
}

// readOutputs reads every output result names into the slot route gives it, once every output has
// one: an output whose name is not plain, or that route refuses, refuses the result before any is read.
func (r *Runner) readOutputs(ctx context.Context, attempt string, result Result,
	route func(o Output) (func(body []byte) error, error)) error {
	slots := make([]func([]byte) error, len(result.Outputs))
	for i, o := range result.Outputs {
		if !regular.Plain(o.Name) {
			return fmt.Errorf("output %q is not a plain relative name", o.Name)
		}
		slot, err := route(o)
		if err != nil {
			return err
		}
		slots[i] = slot
	}
	for i, o := range result.Outputs {
		body, err := r.objects().Get(ctx, outputKey(r.prefix(), attempt, o.Name), o.Size)
		if err != nil {
			return fmt.Errorf("output %s: %w", o.Name, err)
		}
		if digest(body) != o.SHA256 || int64(len(body)) != o.Size {
			return fmt.Errorf("output %s is not what was signed", o.Name)
		}
		if err := slots[i](body); err != nil {
			return fmt.Errorf("output %s: %w", o.Name, err)
		}
	}
	return nil
}

// materialize brings every output back under dir once all of them verify: only the kinds an
// analysis leaves, each exactly the bytes signed, so a refused result writes nothing. It answers the
// SARIF's bytes as they verified beside where they landed.
func (r *Runner) materialize(ctx context.Context, attempt string, result Result, dir string) (expand.RemoteOutput, []byte, error) {
	var bodies [][]byte
	if err := r.readOutputs(ctx, attempt, result, func(o Output) (func([]byte) error, error) {
		switch o.Kind {
		case KindEdges, KindExtra, KindSarif, KindLock:
			return func(body []byte) error { bodies = append(bodies, body); return nil }, nil
		}
		return nil, fmt.Errorf("output %s is a %s, which an analysis does not leave", o.Name, o.Kind)
	}); err != nil {
		return expand.RemoteOutput{}, nil, err
	}
	out := expand.RemoteOutput{Commit: result.Commit, Ref: result.Ref, Digest: result.Digest,
		LockTree: filepath.Join(dir, "lock")}
	if err := os.MkdirAll(out.LockTree, 0o755); err != nil {
		return out, nil, err
	}
	var sarif []byte
	for i, o := range result.Outputs {
		file := filepath.Join(dir, filepath.FromSlash(o.Name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return out, nil, err
		}
		if err := os.WriteFile(file, bodies[i], 0o644); err != nil {
			return out, nil, err
		}
		switch o.Kind {
		case KindEdges:
			out.ResultPath, out.ResultQueryID = file, o.QueryID
		case KindExtra:
			if out.Extra == nil {
				out.Extra = map[string]string{}
			}
			out.Extra[o.QueryID] = file
		case KindSarif:
			out.SarifPath, sarif = file, bodies[i]
		}
	}
	return out, sarif, nil
}

// landTests checks every output against what a run of the granted tests leaves before reading any, and
// writes them only once all have verified, so a refused result changes nothing.
func (r *Runner) landTests(ctx context.Context, attempt string, result Result, root string, tests []string,
	bundle []byte) (runner.TestResult, error) {
	dirs := leftIn(root, tests)
	var out runner.TestResult
	read := false
	left := map[string]map[string][]byte{KindActual: {}, KindTestDatabase: {}}
	err := r.readOutputs(ctx, attempt, result, func(o Output) (func([]byte) error, error) {
		if o.Kind == KindTestResult {
			return func(body []byte) error { read = true; return json.Unmarshal(body, &out) }, nil
		}
		rel, ok := pathIn(o)
		if !ok || !leftBeside(o.Kind, rel, dirs...) {
			return nil, fmt.Errorf("output %s is not what a run of %s leaves", o.Name, strings.Join(tests, ", "))
		}
		return func(body []byte) error { left[o.Kind][rel] = body; return nil }, nil
	})
	if err != nil {
		return out, err
	}
	if !read {
		return out, errors.New("the result names no test outcome")
	}
	// A database lands newer than every fixture, so one built from fixtures edited while the run was
	// away would read as theirs. The result still describes the tests as granted; whoever asked reads
	// them again before keeping it.
	if same, err := asGranted(root, bundle, dirs); err != nil || !same {
		return out, err
	}
	return out, landBeside(root, left[KindActual], left[KindTestDatabase])
}

// landBeside writes what test runs left under root, by slash path: each database whole, then each
// .actual, never through what is not a file where an .actual was.
func landBeside(root string, actuals, databases map[string][]byte) error {
	for rel, archive := range databases {
		if err := replaceDatabase(filepath.Join(root, filepath.FromSlash(rel)), archive); err != nil {
			return err
		}
	}
	for rel, body := range actuals {
		file := filepath.Join(root, filepath.FromSlash(rel))
		if info, err := os.Lstat(file); err == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a file", rel)
		}
		if err := os.WriteFile(file, body, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// replaceDatabase puts a test's database in place whole: unpacked beside it, then swapped in.
func replaceDatabase(db string, archive []byte) error {
	staged := db + ".incoming"
	if err := os.RemoveAll(staged); err != nil {
		return err
	}
	if err := untarGz(archive, staged, databaseLimit); err != nil {
		_ = os.RemoveAll(staged)
		return fmt.Errorf("unpacking %s: %w", filepath.Base(db), err)
	}
	if err := os.RemoveAll(db); err != nil {
		return err
	}
	return os.Rename(staged, db)
}

var objectBytes = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{
	Name: "abom_object_bytes_total",
	Help: "Bytes a pool's coordinator put into the object store or read back from it.",
}, []string{"pool", "direction"})

// metered is the object store as a pool's coordinator uses it, counting what it moves.
type metered struct {
	ObjectStore
	pool string
}

func (m metered) Put(ctx context.Context, key string, body []byte) error {
	if err := m.ObjectStore.Put(ctx, key, body); err != nil {
		return err
	}
	objectBytes.WithLabelValues(m.pool, "put").Add(float64(len(body)))
	return nil
}

func (m metered) Get(ctx context.Context, key string, limit int64) ([]byte, error) {
	body, err := m.ObjectStore.Get(ctx, key, limit)
	objectBytes.WithLabelValues(m.pool, "get").Add(float64(len(body)))
	return body, err
}

func (r *Runner) objects() ObjectStore { return metered{ObjectStore: r.Objects, pool: r.Pool} }
