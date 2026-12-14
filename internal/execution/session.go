package execution

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"time"

	"github.com/advanced-security/codeql-abom/internal/audit"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/regular"
)

// SessionTask is an authoring session a worker runs: the session the coordinator started, the pack
// it works in and the snapshot it reads, each bound by digest, and where the pack is unpacked.
type SessionTask struct {
	Session int64  `json:"session"`
	Request int64  `json:"request,omitempty"`
	Run     int64  `json:"run,omitempty"`
	By      string `json:"by"`
	Model   string `json:"model"`
	// Workspace is the absolute path the pack is unpacked at: in a cluster the coordinator's own, so
	// every path the session names is one landing reads.
	Workspace      string `json:"workspace"`
	PackSHA256     string `json:"packSha256"`
	SnapshotSHA256 string `json:"snapshotSha256"`
	// LimitSeconds is the longest the session may run, within the life of the token its agent holds.
	LimitSeconds int64 `json:"limitSeconds"`
	// Credits bounds what the session may spend, in AI credits; zero sets no bound.
	Credits float64 `json:"credits,omitempty"`
	// Decision is the digest of the signed decision that asked for the session.
	Decision string `json:"decision,omitempty"`
	// Databases are the digests of what a draft reads of each picked repository's database, by
	// repository.
	Databases map[string]string `json:"databases,omitempty"`
}

// SessionInputs are what a session reads beside the pack: the snapshot of the store, and for a draft
// what it reads of each picked repository's database, as DraftDatabases archives it, by repository;
// and the listener its pod is pinned to.
type SessionInputs struct {
	Snapshot  []byte
	Databases map[string][]byte
	Egress    Egress
}

// draftDatabase is what a draft reads of the database at db, as its worker is handed it: the manifest
// naming where its source was, and the archive of that source.
func draftDatabase(db string) ([]byte, error) {
	root, err := os.OpenRoot(db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return archiveIn(root, ".", []string{"codeql-database.yml", "src.zip"}, databaseLimit)
}

// DraftDatabases is draftDatabase of each database at where, by repository, all of them together
// within what a coordinator hands over for one draft, naming the repository whose database is not.
func DraftDatabases(where map[string]string) (map[string][]byte, error) {
	return draftDatabasesWithin(where, databaseLimit)
}

func draftDatabasesWithin(where map[string]string, limit int64) (map[string][]byte, error) {
	out := map[string][]byte{}
	var size int64
	for repository, db := range where {
		archive, err := draftDatabase(db)
		if err != nil {
			return nil, fmt.Errorf("%s's database: %w", repository, err)
		}
		if size += int64(len(archive)); size > limit {
			return nil, fmt.Errorf("%s's database takes the draft's databases past %d bytes", repository, limit)
		}
		out[repository] = archive
	}
	return out, nil
}

// What a session pod's Secret holds beside its grant, each by the variable its container reads it
// from: the Copilot token, which only the agent container is given, and the token the agent's CLI
// admits the worker's connection with, which both are.
const (
	CopilotTokenSecret    = "COPILOT_SDK_AUTH_TOKEN"
	AgentConnectionSecret = "COPILOT_CONNECTION_TOKEN"
)

// SessionManifest is what a worker says a session changed, the test directory beside which its test
// runs left what they leave, and how many reports the session made, ending with which: nothing lands
// until the coordinator has kept every one of them.
type SessionManifest struct {
	Tests   string    `json:"tests,omitempty"`
	Changed []Changed `json:"changed"`
	Reports int64     `json:"reports"`
	Head    string    `json:"head,omitempty"`
}

// Changed is a file a session left different from how it read it, by slash path relative to the
// pack: the digest of what it read, empty for one it created, and of what it left, empty for one it
// removed.
type Changed struct {
	Path   string `json:"path"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

// SessionLanding is what a session left, every byte as its worker signed it.
type SessionLanding struct {
	Manifest SessionManifest
	// Files are the bytes of each file the session left changed, by path.
	Files map[string][]byte
	// Actuals and Databases are what its test runs left directly beside the bound test, by path, each
	// database an archive of its directory.
	Actuals, Databases map[string][]byte
}

// SessionReport is what a worker signs for each report a session makes while it runs: the attempt and
// grant it is for, its place in the chain, the digest of the report before it, and what the session
// kept since.
type SessionReport struct {
	Attempt  string          `json:"attempt"`
	Grant    string          `json:"grant"`
	Identity string          `json:"identity"`
	Chain    string          `json:"chain"`
	Seq      int64           `json:"seq"`
	Prev     string          `json:"prev"`
	Body     json.RawMessage `json:"body"`
}

// Reported is one report the coordinator has verified: its place in the chain, the digest it is known
// by, the digest of the report before it, and what it holds.
type Reported struct {
	Seq          int64
	Digest, Prev string
	Body         []byte
}

// SessionCalls are what a coordinator does while a session's worker runs it.
type SessionCalls struct {
	// Began is told the attempt and its grant's digest once the grant is signed and before the worker
	// is launched, so a coordinator that restarts can read what the worker reported.
	Began func(attempt, grant string) error
	// Keep keeps each report in order as it is verified; an error stops the worker and lands nothing.
	Keep func(Reported) error
	// Land lands what the session left, once its result verifies and every report it made is kept.
	Land func(SessionLanding) error
	// Stop, once closed, asks the worker to stop the session and report what it did.
	Stop <-chan struct{}
}

// maxReport bounds one report of a session: what it kept in the seconds since the one before, of
// events clipped and printouts bounded far below it.
const maxReport = 16 << 20

// RunSession runs one authoring session in a worker of this pool on the pack under root, reading in.
// It keeps each report the worker makes as the worker makes it, asks the worker to stop when
// calls.Stop closes, and hands calls.Land what the session left once the result verifies and every
// report it names is kept. A refused report stops the worker and lands nothing. A receipt is signed
// for every result read, and for a refused report.
func (r *Runner) RunSession(ctx context.Context, root string, t SessionTask, in SessionInputs,
	secrets map[string]string, calls SessionCalls) error {
	began := time.Now()
	if t.Workspace == "" {
		t.Workspace = root
	}
	g, key, err := r.newGrant()
	if err != nil {
		return err
	}
	attempt := g.Attempt
	if t.PackSHA256, err = r.handOver(ctx, root); err != nil {
		return err
	}
	secrets = maps.Clone(secrets)
	if secrets == nil {
		secrets = map[string]string{}
	}
	secrets[AttemptKeySecret] = key
	inputs := []string{snapshotKey(g.Prefix, attempt)}
	if err := r.objects().Put(ctx, inputs[0], in.Snapshot); err != nil {
		return fmt.Errorf("handing over session %d's snapshot: %w", t.Session, err)
	}
	t.SnapshotSHA256 = digest(in.Snapshot)
	for repository, archive := range in.Databases {
		sum := digest(archive)
		inputs = append(inputs, databaseKey(g.Prefix, attempt, sum))
		if err := r.objects().Put(ctx, inputs[len(inputs)-1], archive); err != nil {
			return fmt.Errorf("handing over %s's database for session %d: %w", repository, t.Session, err)
		}
		if t.Databases == nil {
			t.Databases = map[string]string{}
		}
		t.Databases[repository] = sum
	}
	g.Session = &t
	what := fmt.Sprintf("session %d", t.Session)
	waitCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	defer r.Launch.Cleanup(context.WithoutCancel(ctx), attempt)
	grantDigest, launched, err := r.start(waitCtx, g, Launch{Secrets: secrets, Sealed: t.Run != 0, Egress: in.Egress}, what, began,
		func(grant string) error {
			if calls.Began == nil {
				return nil
			}
			return calls.Began(attempt, grant)
		})
	if err != nil {
		return err
	}
	kept := &cursor{}
	refused, waited := r.follow(waitCtx, attempt, grantDigest, kept, calls)
	if refused != nil {
		r.Costs.forget(attempt)
		receipt := Receipt{Attempt: attempt, Grant: grantDigest, Session: t.Session, Verdict: ReceiptRefused,
			Reason: audit.Clip(refused.Error(), maxReason)}
		return errors.Join(fmt.Errorf("%s: %w", what, refused), r.sign(ctx, receipt))
	}
	if waited != nil && !errors.Is(waited, errStopped) {
		// A worker that failed after signing its result still left it; one that did not left nothing.
		if _, err := r.objects().Get(ctx, attestationKey(r.prefix(), attempt), maxSigned); err != nil {
			r.failed(ctx, attempt, launched)
			return fmt.Errorf("the worker for %s: %w", what, waited)
		}
	}
	landed, err := r.settle(ctx, Receipt{Attempt: attempt, Grant: grantDigest, Session: t.Session}, what,
		func(a accepted) error {
			landing, err := r.gather(ctx, attempt, a.Result)
			if err != nil {
				return err
			}
			switch m := landing.Manifest; {
			case m.Reports != kept.seq:
				return fmt.Errorf("the worker says the session made %d reports, and %d are kept", m.Reports, kept.seq)
			case m.Head != kept.head:
				return errors.New("the reports kept do not end with the one the worker says the session made last")
			}
			return calls.Land(landing)
		})
	if err != nil {
		return err
	}
	for seq := int64(1); seq <= kept.seq; seq++ {
		inputs = append(inputs, reportKey(r.prefix(), attempt, seq))
	}
	r.clear(ctx, attempt, landed.Result, inputs...)
	return nil
}

// cursor is how far a session's reports are kept: the last one's place and digest, and how many bytes
// of reports were read to get there.
type cursor struct {
	seq   int64
	head  string
	bytes int64
}

func (r *Runner) reportBudget() int64 {
	if r.ReportBudget > 0 {
		return r.ReportBudget
	}
	return 256 << 20
}

func (r *Runner) reportPoll() time.Duration {
	if r.ReportPoll > 0 {
		return r.ReportPoll
	}
	return 2 * time.Second
}

// follow keeps what a session's worker reports while it runs, asks it to stop when calls.Stop closes
// or a report is refused, and answers once the worker has finished: the refusal, if any, and how the
// worker ended.
func (r *Runner) follow(ctx context.Context, attempt, grant string, c *cursor, calls SessionCalls) (refused, waited error) {
	done := make(chan error, 1)
	go func() { done <- r.Launch.Wait(ctx, attempt) }()
	tick := time.NewTicker(r.reportPoll())
	defer tick.Stop()
	keep := calls.Keep
	if keep == nil {
		keep = func(Reported) error { return nil }
	}
	stop, stopping := calls.Stop, false
	halt := func() {
		if stopping {
			return
		}
		stopping = true
		if err := r.Launch.Stop(context.WithoutCancel(ctx), attempt); err != nil {
			slog.Warn("authoring: asking a session's worker to stop", "attempt", attempt, "error", err)
		}
	}
	read := func() {
		if refused != nil {
			return
		}
		var unread *unreadReport
		switch err := r.collect(ctx, attempt, grant, c, keep); {
		case errors.As(err, &unread):
			slog.Warn("authoring: a session's report could not be read; reading it again", "attempt", attempt,
				"error", err)
		case err != nil:
			refused = err
			halt()
		}
	}
	for {
		select {
		case waited = <-done:
			// Everything the worker reported was written before it finished.
			read()
			return refused, waited
		case <-stop:
			stop = nil
			halt()
		case <-tick.C:
			read()
		}
	}
}

// unreadReport is a report that could not be read, as against one that does not verify: it is read
// again rather than refused.
type unreadReport struct{ err error }

func (e *unreadReport) Error() string { return "reading a report: " + e.err.Error() }
func (e *unreadReport) Unwrap() error { return e.err }

// collect keeps each report the worker has written since the last kept, in order, each verified as
// signed by the pool's identity and the attempt's own key, for this attempt's grant, at its place in
// the chain.
func (r *Runner) collect(ctx context.Context, attempt, grant string, c *cursor, keep func(Reported) error) error {
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	var own *ecdsa.PublicKey
	for {
		signed, err := r.objects().Get(read, reportKey(r.prefix(), attempt, c.seq+1), maxReport)
		switch {
		case errors.Is(err, errNotFound):
			return nil
		case errors.Is(err, errTooLarge):
			return fmt.Errorf("report %d: %w", c.seq+1, err)
		case err != nil:
			return &unreadReport{err}
		}
		if c.bytes += int64(len(signed)); c.bytes > r.reportBudget() {
			return fmt.Errorf("report %d: the session's reports come to more than its budget of %d bytes",
				c.seq+1, r.reportBudget())
		}
		if own == nil {
			if own, err = r.attemptKey(read, attempt, grant); err != nil {
				return fmt.Errorf("report %d: %w", c.seq+1, err)
			}
		}
		rep, err := r.verifyReport(attempt, grant, own, *c, signed)
		if err != nil {
			return fmt.Errorf("report %d: %w", c.seq+1, err)
		}
		if err := keep(rep); err != nil {
			return fmt.Errorf("keeping report %d: %w", rep.Seq, err)
		}
		c.seq, c.head = rep.Seq, rep.Digest
	}
}

// Reports keeps what a session's worker reported for attempt after report after, whose digest is
// head, as a coordinator that restarted reads what the one before it had not kept: each verified as a
// report followed while its worker ran would be.
func (r *Runner) Reports(ctx context.Context, attempt, grant string, after int64, head string,
	keep func(Reported) error) error {
	return r.collect(ctx, attempt, grant, &cursor{seq: after, head: head}, keep)
}

func (r *Runner) verifyReport(attempt, grant string, own *ecdsa.PublicKey, c cursor, signed []byte) (Reported, error) {
	rep, id, err := opened[SessionReport](r, signed, authz.PredicateSessionReport, own)
	if err != nil {
		return Reported{}, err
	}
	switch {
	case rep.Attempt != attempt || rep.Grant != grant || rep.Identity != id:
		return Reported{}, errors.New("it is for another attempt, grant or identity")
	case rep.Seq != c.seq+1:
		return Reported{}, fmt.Errorf("it says it is report %d", rep.Seq)
	case rep.Prev != c.head:
		return Reported{}, errors.New("it does not follow the report kept before it")
	}
	return Reported{Seq: rep.Seq, Digest: digest(signed), Prev: rep.Prev, Body: rep.Body}, nil
}

// gather reads everything a session's result lists, and accepts it only as a whole that agrees with
// itself: one manifest, a file for each change that left one and for no other, and what a run leaves
// only directly beside the bound test. Nothing is read before every name and kind is.
func (r *Runner) gather(ctx context.Context, attempt string, result Result) (SessionLanding, error) {
	l := SessionLanding{Files: map[string][]byte{}, Actuals: map[string][]byte{}, Databases: map[string][]byte{}}
	// The files land in the pack, which a worker refuses past packLimit.
	var files int64
	for _, o := range result.Outputs {
		if o.Kind == KindFile {
			files += o.Size
		}
	}
	if files > packLimit {
		return l, fmt.Errorf("the files the session left come to more than the pack's %d MB", packLimit>>20)
	}
	into := map[string]map[string][]byte{KindFile: l.Files, KindActual: l.Actuals, KindTestDatabase: l.Databases}
	manifest := false
	err := r.readOutputs(ctx, attempt, result, func(o Output) (func([]byte) error, error) {
		if o.Kind == KindManifest && o.Name == manifestName && !manifest {
			manifest = true
			return func(body []byte) error { return json.Unmarshal(body, &l.Manifest) }, nil
		}
		if rel, ok := pathIn(o); ok {
			return func(body []byte) error { into[o.Kind][rel] = body; return nil }, nil
		}
		return nil, fmt.Errorf("output %s is a %s, which a session does not leave", o.Name, o.Kind)
	})
	if err != nil {
		return l, err
	}
	if !manifest {
		return l, errors.New("the result names no manifest of what the session changed")
	}
	return l, l.agrees()
}

// agrees checks that what a landing holds is what its manifest says, path by path.
func (l SessionLanding) agrees() error {
	m := l.Manifest
	if m.Tests != "" && !regular.Plain(m.Tests) {
		return fmt.Errorf("%q is not a plain relative name", m.Tests)
	}
	left := map[string]string{}
	for _, c := range m.Changed {
		if _, twice := left[c.Path]; twice || !regular.Plain(c.Path) || c.Before == c.After {
			return fmt.Errorf("the manifest's change to %q is not one change to a plain relative name", c.Path)
		}
		left[c.Path] = c.After
		if body, ok := l.Files[c.Path]; c.After != "" && (!ok || digest(body) != c.After) {
			return fmt.Errorf("%s is not what the manifest says the session left there", c.Path)
		}
	}
	for p := range l.Files {
		if left[p] == "" {
			return fmt.Errorf("%s came back, and the manifest names no file the session left there", p)
		}
	}
	return CheckBeside(m.Tests, l.Actuals, l.Databases)
}

// CheckBeside refuses what a session's test runs left unless each .actual and each database sits
// directly beside the test directory tests, a slash path: the one the coordinator bound the session
// to, not the one its worker named.
func CheckBeside(tests string, actuals, databases map[string][]byte) error {
	for kind, left := range map[string]map[string][]byte{KindActual: actuals, KindTestDatabase: databases} {
		for rel := range left {
			if !leftBeside(kind, rel, tests) {
				return fmt.Errorf("%s is not what a run of %s leaves", rel, tests)
			}
		}
	}
	return nil
}

// LandBeside writes what a session's test runs left beside the test directory tests, under root:
// each .actual, and each database whole, once CheckBeside admits them.
func LandBeside(root, tests string, actuals, databases map[string][]byte) error {
	if err := CheckBeside(tests, actuals, databases); err != nil {
		return err
	}
	return landBeside(root, actuals, databases)
}
