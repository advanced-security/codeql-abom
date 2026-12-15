package demo

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authoring"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/scenario"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// What a problem contradicts.
const (
	// RuleAttribution is a principal outside the Demo's roster.
	RuleAttribution = "attribution"
	// RuleDecision is a decision that does not verify, or allowed a role what it may not do.
	RuleDecision = "decision"
	// RuleTimeline is something stamped before what it follows, or after the Demo was made.
	RuleTimeline = "timeline"
	// RuleSession is a session that did not work as ABOM's gate makes one work.
	RuleSession = "session"
	// RuleReference is a citation of lines, a commit or a repository the Demo does not hold.
	RuleReference = "reference"
	// RuleToolchain is a mark or a run made under a CodeQL the Demo's history does not name.
	RuleToolchain = "toolchain"
)

// Problem is one way a Demo's history contradicts itself or the instance holding it.
type Problem struct {
	Rule string `json:"rule"`
	// Subject is what it is about, as a reader finds it: "request 3", "session 5".
	Subject string `json:"subject"`
	Detail  string `json:"detail"`
}

func (p Problem) String() string { return p.Rule + ": " + p.Subject + ": " + p.Detail }

// Check lists where the history stamped up to at contradicts itself.
func Check(ctx context.Context, ws Workspace, at time.Time) ([]Problem, error) {
	c := &checker{ctx: ctx, ws: ws, at: at, files: Files{Layout: ws.Layout, Manifest: ws.Manifest},
		lines: map[string][]string{}}
	for _, rule := range []func() error{c.decisions, c.requests, c.queries, c.runs} {
		if err := rule(); err != nil {
			return nil, err
		}
	}
	return c.problems, nil
}

type checker struct {
	ctx      context.Context
	ws       Workspace
	at       time.Time
	files    Files
	problems []Problem
	// lines holds each file read, by repository@commit:path; nil for one that is not there.
	lines map[string][]string
}

func (c *checker) problem(rule, subject, format string, a ...any) {
	c.problems = append(c.problems, Problem{Rule: rule, Subject: subject, Detail: fmt.Sprintf(format, a...)})
}

// stamp parses a recorded time and reports whether it belongs to the Demo's history.
func (c *checker) stamp(subject, what, at string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		c.problem(RuleTimeline, subject, "its %s, %q, is not a time", what, at)
		return time.Time{}, false
	}
	return t, !t.After(c.at)
}

// before reports a stamp earlier than one it follows, at second precision where stamps have it.
func (c *checker) before(subject, what string, at time.Time, follows string, from time.Time) {
	if at.Before(from.Truncate(time.Second)) {
		c.problem(RuleTimeline, subject, "%s at %s, before %s at %s", what, stamped(at), follows, stamped(from))
	}
}

func stamped(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// persona is the persona named username, which every person in a Demo's history is.
func (c *checker) persona(subject, did, username string) {
	if !slices.ContainsFunc(c.ws.Manifest.Personas, func(p scenario.Persona) bool { return p.Username == username }) {
		c.problem(RuleAttribution, subject, "%s by %q, who is none of the Demo's personas", did, username)
	}
}

// decisions checks each decision verifies and was made for a persona whose role allows it.
func (c *checker) decisions() error {
	logged, err := c.ws.Store.Assertions(0, 0)
	if err != nil {
		return err
	}
	init := authz.Local("command line")
	for _, e := range logged {
		if e.PredicateType != authz.PredicateDecision {
			continue
		}
		subject := "decision " + short(e.Digest)
		d, err := c.ws.Store.VerifiedDecision(e.Digest)
		if err != nil {
			c.problem(RuleDecision, subject, "does not verify against the Demo's own key: %v", err)
			continue
		}
		if _, ours := c.stamp(subject, "issue", d.IssuedAt()); !ours {
			continue
		}
		subject = d.Operation() + " " + subject
		principal := d.Principal()
		if principal == init && d.Operation() == authz.OpDeclareScope {
			continue
		}
		i := slices.IndexFunc(c.ws.Manifest.Personas, func(p scenario.Persona) bool { return p.Principal() == principal })
		if i < 0 {
			c.problem(RuleAttribution, subject, "was made for %s, who is none of the Demo's personas", principal.Called())
			continue
		}
		persona := c.ws.Manifest.Personas[i]
		if op, known := authz.Lookup(d.Operation()); d.Allowed() && (!known || !op.Permits(persona.Role)) {
			c.problem(RuleDecision, subject, "allowed %s, an %s, what takes a role of %s", persona.Username,
				persona.Role, cmp.Or(op.Role, "nobody's"))
		}
	}
	return nil
}

// requests checks each request, the examples it cites and the sessions that worked on it.
func (c *checker) requests() error {
	requests, err := c.ws.Store.QueryRequests()
	if err != nil {
		return err
	}
	for _, r := range requests {
		subject := fmt.Sprintf("request %d", r.RowID)
		created, ours := c.stamp(subject, "creation", r.CreatedAt)
		if !ours {
			continue
		}
		c.persona(subject, "filed", r.RequestedBy)
		for i, e := range r.Examples {
			if e.URL != "" {
				c.example(fmt.Sprintf("%s example %d", subject, i+1), e)
			}
		}
		sessions, err := c.ws.Store.AuthoringSessions(r.RowID)
		if err != nil {
			return err
		}
		trees, err := c.ws.Store.AuthoringASTs(r.RowID)
		if err != nil {
			return err
		}
		for _, s := range sessions {
			if err := c.session(s, "its request was filed", created, trees); err != nil {
				return err
			}
		}
	}
	return nil
}

// example checks an example was read from the lines it cites, at the commit the Demo serves.
func (c *checker) example(subject string, e store.RequestExample) {
	repo, ok := c.ws.Manifest.Has(e.Repository)
	switch {
	case !ok:
		c.problem(RuleReference, subject, "cites %s, which the Demo does not serve", cmp.Or(e.Repository, e.URL))
		return
	case e.Commit != repo.Commit:
		c.problem(RuleReference, subject, "cites %s at %q, and the Demo serves it at %s", e.Repository, e.Commit, repo.Commit)
		return
	}
	lines := c.read(e.Repository, e.Commit, e.Path)
	switch {
	case lines == nil:
		c.problem(RuleReference, subject, "cites %s, which %s does not hold", e.Path, e.Repository)
	case e.StartLine < 1 || e.EndLine < e.StartLine || e.EndLine > len(lines):
		c.problem(RuleReference, subject, "cites lines %d to %d of %s, which has %d", e.StartLine, e.EndLine, e.Path,
			len(lines))
	case strings.TrimSuffix(e.Text, "\n") != strings.Join(lines[e.StartLine-1:e.EndLine], "\n"):
		c.problem(RuleReference, subject, "is not what lines %d to %d of %s hold", e.StartLine, e.EndLine, e.Path)
	}
}

// read is a file's lines at a commit of a Demo repository, nil where it holds no such file.
func (c *checker) read(repository, commit, path string) []string {
	key := repository + "@" + commit + ":" + path
	if lines, seen := c.lines[key]; seen {
		return lines
	}
	batch, err := c.files.CommitFiles(c.ctx, repository, commit, []string{path})
	var lines []string
	if f, ok := batch.Files[path]; err == nil && ok && f.Unread == "" {
		lines = strings.Split(strings.TrimSuffix(f.Text, "\n"), "\n")
	}
	c.lines[key] = lines
	return lines
}

// session checks a session started after what it works on, kept its entries in range, and reports its spend.
func (c *checker) session(s store.AuthoringSession, follows string, from time.Time, trees []store.AuthoringAST) error {
	subject := fmt.Sprintf("session %d", s.RowID)
	started, ours := c.stamp(subject, "start", s.StartedAt)
	if !ours {
		return nil
	}
	c.persona(subject, "started", s.StartedBy)
	c.before(subject, "started", started, follows, from)
	if s.EndedAt == "" {
		c.problem(RuleSession, subject, "is %s, and a Demo is made only of sessions that ended", s.State)
		return nil
	}
	ended, ours := c.stamp(subject, "end", s.EndedAt)
	if !ours {
		c.problem(RuleTimeline, subject, "ended at %s, after the Demo was made", s.EndedAt)
		return nil
	}
	c.before(subject, "ended", ended, "it started", started)
	if s.State == store.SessionFinished && (s.Model == "" || s.ModelCalls == nil || *s.ModelCalls == 0 ||
		s.InputTokens == nil || *s.InputTokens == 0) {
		c.problem(RuleSession, subject, "finished with no model, model calls or tokens on record")
	}
	kept := 0
	if err := c.ws.Store.WalkAudit(store.AuditFilter{Session: s.RowID}, func(e store.AuthoringEvent) error {
		kept++
		at, _ := c.stamp(subject, "event", e.At)
		c.before(subject, fmt.Sprintf("its %s %s event", e.Hook, e.Tool), at, "it started", started)
		if at.After(ended.Add(time.Second)) {
			c.problem(RuleTimeline, subject, "its %s %s event at %s, after it ended at %s", e.Hook, e.Tool, e.At,
				s.EndedAt)
		}
		return nil
	}); err != nil {
		return err
	}
	if kept == 0 {
		c.problem(RuleSession, subject, "kept no event")
	}
	for _, tree := range trees {
		if tree.SessionID != s.RowID {
			continue
		}
		at, _ := c.stamp(subject, "tree", tree.PrintedAt)
		if at.Before(started.Truncate(time.Second)) || at.After(ended.Add(time.Second)) {
			c.problem(RuleTimeline, subject, "printed a tree at %s, outside the %s to %s it ran", tree.PrintedAt,
				s.StartedAt, s.EndedAt)
		}
		if !c.ranUnder(tree.CLIVersion) {
			c.problem(RuleToolchain, subject, "printed a tree under CodeQL %q, none of the releases the Demo's history names",
				tree.CLIVersion)
		}
	}
	return nil
}

// queries checks each requested query was proven and each advanced version had passed first.
func (c *checker) queries() error {
	ids, trees, err := c.targets()
	if err != nil {
		return err
	}
	tested := testedVersions{passed: map[string]time.Time{}, newest: map[string]time.Time{}}
	for _, id := range ids {
		if err := c.proven(id, trees[id], tested); err != nil {
			return err
		}
	}
	return c.staged(ids, tested)
}

// targets are the queries requests are about, and the trees of each one's fixtures printed in the history.
func (c *checker) targets() ([]string, map[string][]tree, error) {
	requests, err := c.ws.Store.QueryRequests()
	if err != nil {
		return nil, nil, err
	}
	trees := map[string][]tree{}
	var ids []string
	for _, r := range requests {
		if r.QueryID == "" || slices.Contains(ids, r.QueryID) {
			continue
		}
		ids = append(ids, r.QueryID)
		// A session's trees and those ABOM printed outside one.
		asts, err := c.ws.Store.QueryASTs(r.QueryID)
		if err != nil {
			return nil, nil, err
		}
		for _, a := range asts {
			if at, ours := c.printedTree(a); ours {
				trees[r.QueryID] = append(trees[r.QueryID], tree{at: at, fixtures: a.TestDigest})
			}
		}
	}
	return ids, trees, nil
}

// tree is when a tree was printed, and the fixtures it was printed from.
type tree struct {
	at       time.Time
	fixtures string
}

// printedTree checks a tree ABOM printed outside a session, which its session's check does not
// read, and reports when it was printed where that is part of the history.
func (c *checker) printedTree(tree store.AuthoringAST) (time.Time, bool) {
	if tree.SessionID != 0 {
		at, err := time.Parse(time.RFC3339Nano, tree.PrintedAt)
		return at, err == nil && !at.After(c.at)
	}
	subject := fmt.Sprintf("%s tree %d", tree.QueryID, tree.RowID)
	at, ours := c.stamp(subject, "printing", tree.PrintedAt)
	if !ours {
		return at, false
	}
	c.persona(subject, "printed a tree", tree.PrintedBy)
	if !c.ranUnder(tree.CLIVersion) {
		c.problem(RuleToolchain, subject, "was printed under CodeQL %q, none of the releases the Demo's history names",
			tree.CLIVersion)
	}
	return at, true
}

// testedVersions is when each version of a query, by id@version, first passed and was last tested.
type testedVersions struct{ passed, newest map[string]time.Time }

// proven checks a query's first pass followed a failure over its fixtures and a tree of them, and notes
// when each version passed and was last tested.
func (c *checker) proven(id string, trees []tree, tested testedVersions) error {
	tests, err := c.ws.Store.QueryTestsOf(id)
	if err != nil {
		return err
	}
	// A version keeps its newest result under each CodeQL, so a re-test after the Demo was made may have
	// replaced what showed the order its history ran in.
	replaced := slices.ContainsFunc(tests, func(t store.QueryTest) bool {
		at, err := time.Parse(time.RFC3339Nano, t.RanAt)
		return err == nil && at.After(c.at)
	})
	first := true
	var newest *store.QueryTest
	var ran []store.QueryTest
	for _, t := range sortedByRun(tests) {
		subject := fmt.Sprintf("%s test at %s", id, t.RanAt)
		at, ours := c.stamp(subject, "run", t.RanAt)
		if !ours {
			if !at.IsZero() {
				tested.newest[id+"@"+t.QueryVersion] = at
			}
			continue
		}
		before := ran
		ran = append(ran, t)
		newest = &t
		tested.newest[id+"@"+t.QueryVersion] = at
		if !c.ranUnder(t.CLIVersion) {
			c.problem(RuleToolchain, subject, "ran under CodeQL %q, none of the releases the Demo's history names",
				t.CLIVersion)
		}
		if !t.Passed {
			continue
		}
		if _, seen := tested.passed[id+"@"+t.QueryVersion]; !seen {
			tested.passed[id+"@"+t.QueryVersion] = at
		}
		if !first || replaced {
			continue
		}
		first = false
		if !authoring.FailedFirst(t, before) {
			c.problem(RuleSession, subject, "passed before any test of %s failed on what its fixtures mark", id)
		}
		// The gate asks for a tree of the fixtures the tests failed over; fixtures added beside them need none.
		shown := []string{t.FixturesDigest}
		for _, f := range before {
			if authoring.Credits(f, t) {
				shown = append(shown, f.FixturesDigest)
			}
		}
		if !slices.ContainsFunc(trees, func(p tree) bool {
			return p.fixtures != "" && slices.Contains(shown, p.fixtures) && !p.at.After(at)
		}) {
			c.problem(RuleSession, subject, "passed before any tree of %s's fixtures was printed", id)
		}
	}
	// The newest test must have run under the release the history ends under.
	if newest != nil && !replaced && newest.CLIVersion != c.ws.Manifest.CodeQL {
		c.problem(RuleToolchain, id, "was last tested under CodeQL %q, and the Demo's history ends under %q",
			newest.CLIVersion, c.ws.Manifest.CodeQL)
	}
	return nil
}

// staged checks each advanced version was advanced by a persona when a test of it had passed.
func (c *checker) staged(ids []string, tested testedVersions) error {
	stages, err := c.ws.Store.QueryStages()
	if err != nil {
		return err
	}
	for _, q := range stages {
		if !slices.Contains(ids, q.QueryID) {
			continue
		}
		subject := fmt.Sprintf("%s %s", q.QueryID, short(q.QueryVersion))
		staged, ours := c.stamp(subject, "advance", q.AdvancedAt)
		if !ours {
			continue
		}
		c.persona(subject, "advanced to "+q.Stage, q.AdvancedBy)
		if q.Stage == store.StageDev {
			// The store moves a version back to dev whatever its tests say.
			continue
		}
		key := q.QueryID + "@" + q.QueryVersion
		// A version keeps its newest result under each CodeQL, so one after the advance may have replaced
		// the pass it relied on, and the order is not known.
		passed, ok := tested.passed[key]
		if (ok && !passed.After(staged)) || tested.newest[key].After(staged) {
			continue
		}
		c.problem(RuleTimeline, subject, "is at %s, and no test of it had passed when it was advanced", q.Stage)
	}
	return nil
}

// ranUnder is whether the Demo's history names cli: the release it ends under, or one before.
func (c *checker) ranUnder(cli string) bool {
	return cli == c.ws.Manifest.CodeQL || slices.Contains(c.ws.Manifest.Earlier, cli)
}

func sortedByRun(tests []store.QueryTest) []store.QueryTest {
	out := slices.Clone(tests)
	slices.SortStableFunc(out, func(a, b store.QueryTest) int {
		ta, _ := time.Parse(time.RFC3339Nano, a.RanAt)
		tb, _ := time.Parse(time.RFC3339Nano, b.RanAt)
		return ta.Compare(tb)
	})
	return out
}

// runs checks each run's requester, CodeQL, commits and cited lines.
func (c *checker) runs() error {
	runs, err := c.ws.Store.AnalysisRuns()
	if err != nil {
		return err
	}
	for _, listed := range runs {
		subject := fmt.Sprintf("run %d", listed.RowID)
		created, ours := c.stamp(subject, "request", listed.CreatedAt)
		if !ours {
			continue
		}
		run, err := c.ws.Store.AnalysisRun(listed.RowID)
		if err != nil {
			return err
		}
		c.persona(subject, "asked for", run.RequestedBy)
		finished := created
		if run.FinishedAt != "" {
			var ours bool
			if finished, ours = c.stamp(subject, "end", run.FinishedAt); !ours {
				c.problem(RuleTimeline, subject, "ended at %s, after the Demo was made", run.FinishedAt)
			}
			c.before(subject, "ended", finished, "it was asked for", created)
		}
		if run.CLIVersion != "" && !c.ranUnder(run.CLIVersion) {
			c.problem(RuleToolchain, subject, "ran under CodeQL %q, none of the releases the Demo's history names",
				run.CLIVersion)
		}
		for _, m := range run.Members {
			if err := c.member(subject, run, m, finished); err != nil {
				return err
			}
		}
		drafts, err := c.ws.Store.DraftSessions(listed.RowID)
		if err != nil {
			return err
		}
		for _, d := range drafts {
			if err := c.session(d.AuthoringSession, "its run was asked for", created, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// member checks one repository of a run: its commit, cited lines and who made findings.
func (c *checker) member(run string, r store.AnalysisRun, m store.AnalysisMember, finished time.Time) error {
	subject := run + " member " + m.Repository
	repo, ok := c.ws.Manifest.Has(m.Repository)
	switch {
	case !ok:
		c.problem(RuleReference, subject, "is a repository the Demo does not serve")
		return nil
	case m.Commit != "" && m.Commit != repo.Commit:
		c.problem(RuleReference, subject, "was analyzed at %s, and the Demo serves %s", m.Commit, repo.Commit)
		return nil
	case !m.Counted:
		return nil
	}
	found, err := c.ws.Store.RunFindings(r.RowID, m.Repository, "", memberResults)
	if err != nil {
		return err
	}
	if found.Truncated {
		c.problem(RuleReference, subject, "reported more than the %d results the check reads", memberResults)
	}
	for _, f := range found.Findings {
		what := fmt.Sprintf("%s's result at %s:%d", f.RuleID, f.FilePath, f.StartLine)
		if lines := c.read(m.Repository, repo.Commit, f.FilePath); lines == nil || f.StartLine > len(lines) {
			c.problem(RuleReference, subject, "%s cites a line %s does not hold", what, m.Repository)
		}
		c.conversion(subject, what, f, finished)
	}
	return nil
}

// conversion checks who made a finding of a held result, and that it followed the run.
func (c *checker) conversion(subject, what string, f store.RunFinding, finished time.Time) {
	if f.ConvertedBy == "" {
		return
	}
	converted, ours := c.stamp(subject, "conversion", f.ConvertedAt)
	if !ours {
		return
	}
	c.persona(subject, "made a finding of "+what, f.ConvertedBy)
	c.before(subject, "made a finding of "+what, converted, "the run ended", finished)
}

// memberResults is the most results of one run member the check reads.
const memberResults = 100_000

func short(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}
