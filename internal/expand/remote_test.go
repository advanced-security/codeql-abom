package expand

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/lockfile"
	"github.com/advanced-security/codeql-abom/internal/sourcepolicy"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// visibility answers the source policy's questions with one repository visibility for everything.
type visibility string

func (v visibility) SourceAccess(_ context.Context, repository string) (catalog.SourceAccess, error) {
	return catalog.SourceAccess{Repository: repository, Visibility: string(v)}, nil
}
func (visibility) DefaultSetup(context.Context, string) (catalog.DefaultSetup, error) {
	return catalog.DefaultSetup{}, nil
}
func (visibility) CheckScanningAccess(context.Context, string) error { return nil }

func policyOf(v visibility) *sourcepolicy.Policy {
	return &sourcepolicy.Policy{Read: v, Owned: func(string) (bool, error) { return false, nil }}
}

type remoteFunc func(ctx context.Context, t RemoteTask, dir string) (RemoteOutput, error)

func (f remoteFunc) Run(ctx context.Context, t RemoteTask, dir string) (RemoteOutput, error) {
	return f(ctx, t, dir)
}

// remoteHarness has the coordinator hand every batch to a worker built from the same fakes, which
// holds no store: a worker that read or wrote one would panic here.
func remoteHarness(t *testing.T) (*harness, *[]RemoteTask) {
	h := newHarness(t)
	worker := &Expander{Fetcher: h, Builder: h, CodeQL: h, Decode: h.decode}
	var tasks []RemoteTask
	h.expander.Remote = remoteFunc(func(ctx context.Context, task RemoteTask, dir string) (RemoteOutput, error) {
		h.mu.Lock()
		tasks = append(tasks, task)
		h.mu.Unlock()
		return worker.AnalyzeTask(ctx, task, dir)
	})
	// Before the store closes: a pool left standing would go on writing to it.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := h.expander.Settle(ctx); err != nil {
			t.Errorf("settling the pool the test left standing: %v", err)
		}
	})
	return h, &tasks
}

// A batch analyzed elsewhere settles exactly as one analyzed here: the worker fetches and runs
// CodeQL, and the coordinator records the content, the lock, the ledger and the edges.
func TestABatchAnalyzedByAWorkerSettlesAsOneAnalyzedHere(t *testing.T) {
	h, tasks := remoteHarness(t)
	h.files["gradle/actions"] = map[string]string{".github/workflows/actions.lock": "lockVersion: 0.0.3\n"}
	h.enqueue(item("gradle", "actions", "setup-gradle", 1), item("gradle", "actions", "wrapper-validation", 1))

	stats := h.run(10)

	if len(*tasks) != 1 || (*tasks)[0].Owner != "gradle" || (*tasks)[0].Repo != "actions" || len((*tasks)[0].Queries) == 0 {
		t.Fatalf("tasks = %+v, want one for gradle/actions naming its queries", *tasks)
	}
	if (*tasks)[0].Admitted != "public" {
		t.Errorf("the task says it was admitted as %q; want the source policy's reason", (*tasks)[0].Admitted)
	}
	if stats.Processed != 1 || stats.Items != 2 || len(h.fetched) != 1 || len(h.built) != 1 {
		t.Errorf("stats %+v, fetched %v, built %v", stats, h.fetched, h.built)
	}
	for _, key := range []string{"gradle/actions/setup-gradle", "gradle/actions/wrapper-validation"} {
		if status, sha, _ := statusOf(t, h.store, key); status != store.StatusDone || sha != "sha-actions" {
			t.Errorf("%s = %s at %s", key, status, sha)
		}
	}
	var content, runs, locks int
	for query, n := range map[string]*int{
		`SELECT COUNT(*) FROM abom_commit_content WHERE repository = 'gradle/actions'`: &content,
		`SELECT COUNT(*) FROM abom_query_run WHERE repository = 'gradle/actions'`:      &runs,
		`SELECT COUNT(*) FROM abom_lock_coverage WHERE repository = 'gradle/actions'`:  &locks,
	} {
		if err := h.store.DB().QueryRow(query).Scan(n); err != nil {
			t.Fatal(err)
		}
	}
	if content != 1 || runs == 0 || locks == 0 {
		t.Errorf("recorded content %d, runs %d, lock readings %d; want each from the worker's output", content, runs, locks)
	}

	// The same commit again: the worker's output answers nothing the ledger does not already hold.
	if _, err := h.store.DB().Exec(`UPDATE abom_frontier SET status = 'pending' WHERE owner = 'gradle'`); err != nil {
		t.Fatal(err)
	}
	if again := h.run(2); again.Skipped != 1 {
		t.Errorf("a second analysis of the same commit was not skipped from the ledger: %+v", again)
	}
	var rerun int
	if err := h.store.DB().QueryRow(`SELECT COUNT(*) FROM abom_query_run WHERE repository = 'gradle/actions'`).Scan(&rerun); err != nil || rerun != runs {
		t.Errorf("gradle/actions has %d runs after the second analysis, want the %d it had", rerun, runs)
	}
}

// A starting point with nothing to analyze is the worker's answer to give and the coordinator's to
// settle, as it is here.
func TestAWorkersNothingToAnalyzeSettlesAStartingPointAsNothing(t *testing.T) {
	h, _ := remoteHarness(t)
	h.fetchErr["octo/empty"] = &NothingToAnalyze{Tree: Tree{Ref: "HEAD", SHA: "sha-empty"}, Why: "octo/empty has no workflows or action manifest"}
	h.enqueue(item("octo", "empty", "", 0))

	h.run(10)

	status, sha, _ := statusOf(t, h.store, "octo/empty")
	if status != store.StatusNothing || !strings.HasPrefix(sha, "sha-empty") {
		t.Errorf("octo/empty = %s at %s, want nothing at its commit", status, sha)
	}
}

// Admission is the coordinator's: a worker holds no store and cannot ask whether a repository is
// declared or licensed. A repository the source policy refuses is never handed to one, and settles
// exactly as the same refusal settles a local fetch.
func TestARepositoryTheSourcePolicyRefusesIsNeverHandedToAWorker(t *testing.T) {
	h, tasks := remoteHarness(t)
	h.expander.SourcePolicy = policyOf("private")
	h.enqueue(item("stranger", "tool", "", 1))

	h.run(10)

	if len(*tasks) != 0 || len(h.fetched) != 0 {
		t.Fatalf("tasks %+v and fetches %v for a refused repository", *tasks, h.fetched)
	}
	var status, reason string
	if err := h.store.DB().QueryRow(`SELECT status, COALESCE(reason, '') FROM abom_frontier WHERE node_key = 'stranger/tool'`).
		Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != store.StatusUnavailable || !strings.Contains(reason, sourcepolicy.RefusalPrefix) {
		t.Errorf("stranger/tool = %s (%q); want unavailable for the policy's reason", status, reason)
	}
}

// With no source policy there is nobody to admit anything, so nothing is fetched, here or by a worker.
func TestNothingIsFetchedWithoutASourcePolicy(t *testing.T) {
	for _, remote := range []bool{false, true} {
		h := newHarness(t)
		if remote {
			h, _ = remoteHarness(t)
		}
		h.expander.SourcePolicy = nil
		h.enqueue(item("gradle", "actions", "setup-gradle", 1))

		h.run(10)

		if len(h.fetched) != 0 {
			t.Errorf("remote=%v: fetched %v with no source policy to admit it", remote, h.fetched)
		}
	}
}

// A task arrives inside a grant the coordinator signed, so one that names no admission is one some
// path built without asking: the worker refuses it before fetching anything, and for good, since
// the same task asked again names no admission either.
func TestAWorkerRefusesATaskThatNamesNoAdmission(t *testing.T) {
	h := newHarness(t)
	worker := &Expander{Fetcher: h, Builder: h, CodeQL: h, Decode: h.decode}

	_, err := worker.AnalyzeTask(context.Background(), RemoteTask{Owner: "gradle", Repo: "actions"}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "admission") || !IsUnavailable(err) {
		t.Fatalf("AnalyzeTask = %v; want the unadmitted task refused for good", err)
	}
	if len(h.fetched) != 0 {
		t.Errorf("fetched %v for an unadmitted task", h.fetched)
	}
}

// located stands in for a checkout that clones from origin, recording each origin it is moved to and
// the origin each fetch went through.
type located struct {
	Fetcher
	origin      string
	moved       *[]string
	fetchedFrom *[]string
}

func (l located) Origin() string { return l.origin }

func (l located) SparsePatterns() []string { return sparsePatternsOf(l.Fetcher) }

func (l located) Fetch(ctx context.Context, dest, owner, repo, ref string) (Tree, error) {
	if l.fetchedFrom != nil {
		*l.fetchedFrom = append(*l.fetchedFrom, l.origin)
	}
	return l.Fetcher.Fetch(ctx, dest, owner, repo, ref)
}

func (l located) At(origin string) (Fetcher, error) {
	*l.moved = append(*l.moved, origin)
	l.origin = origin
	return l, nil
}

// A worker clones from where the coordinator clones, never from a default of its own: on an
// enterprise host, or a simulated one, the same owner/repo on github.com is a different repository.
func TestAWorkerClonesFromTheOriginTheCoordinatorClonesFrom(t *testing.T) {
	h := newHarness(t)
	var coordinatorMoved, workerMoved, fetchedFrom []string
	h.expander.Fetcher = located{Fetcher: h, origin: "https://ghe.example", moved: &coordinatorMoved}
	worker := &Expander{Fetcher: located{Fetcher: h, origin: "https://github.com", moved: &workerMoved, fetchedFrom: &fetchedFrom},
		Builder: h, CodeQL: h, Decode: h.decode}
	var tasks []RemoteTask
	h.expander.Remote = remoteFunc(func(ctx context.Context, task RemoteTask, dir string) (RemoteOutput, error) {
		tasks = append(tasks, task)
		return worker.AnalyzeTask(ctx, task, dir)
	})
	h.enqueue(item("gradle", "actions", "setup-gradle", 1))

	h.run(10)

	if len(tasks) != 1 || tasks[0].Origin != "https://ghe.example" {
		t.Fatalf("tasks = %+v; want one naming the origin the coordinator clones from", tasks)
	}
	if !slices.Equal(workerMoved, []string{"https://ghe.example"}) || !slices.Equal(fetchedFrom, []string{"https://ghe.example"}) {
		t.Errorf("the worker was moved to %v and fetched from %v; want it cloning once from the task's origin",
			workerMoved, fetchedFrom)
	}
	if len(coordinatorMoved) != 0 {
		t.Errorf("the coordinator's own checkout was moved to %v", coordinatorMoved)
	}
}

// A task that names no origin is one some path built without saying where to clone: a worker that
// fell back to its own default would read whatever github.com holds under that name.
func TestAWorkerRefusesATaskThatNamesNoOrigin(t *testing.T) {
	h := newHarness(t)
	var moved []string
	worker := &Expander{Fetcher: located{Fetcher: h, origin: "https://github.com", moved: &moved},
		Builder: h, CodeQL: h, Decode: h.decode}

	_, err := worker.AnalyzeTask(context.Background(), RemoteTask{Owner: "gradle", Repo: "actions", Admitted: "public"}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "origin") || !IsUnavailable(err) {
		t.Fatalf("AnalyzeTask = %v; want the task with no origin refused for good", err)
	}
	if len(h.fetched) != 0 || len(moved) != 0 {
		t.Errorf("fetched %v, moved to %v, for a task naming no origin", h.fetched, moved)
	}
}

// lanesHarness drains a two-lane suite through workers, then changes the findings lane, so the next
// pass has the graph lane on record and the findings lane outstanding. answer stands in for the
// worker on that next pass.
func lanesHarness(t *testing.T, answer func(*Expander, context.Context, RemoteTask, string) (RemoteOutput, error)) (*harness, *[]RemoteTask) {
	t.Helper()
	h, a := findingsHarness(t)
	worker := &Expander{Fetcher: h, Builder: h, CodeQL: h, Analyzer: a, Decode: h.decode}
	var tasks []RemoteTask
	drained := false
	h.expander.Remote = remoteFunc(func(ctx context.Context, task RemoteTask, dir string) (RemoteOutput, error) {
		if !drained {
			return worker.AnalyzeTask(ctx, task, dir)
		}
		tasks = append(tasks, task)
		return answer(worker, ctx, task, dir)
	})
	h.enqueue(item("actions", "checkout", "", 1))
	for range 10 {
		if h.pending() == 0 {
			break
		}
		runBound(t, h)
	}
	drained = true
	bindLanes(t, h, "abom/edges", "Injection.ql")
	h.requeueDirect()
	return h, &tasks
}

// A worker runs only the lanes the ledger lacks at the commit, as a database built here would: a
// findings change sends the findings lane, and the graph lane the ledger holds stays home.
func TestAWorkerRunsOnlyTheLanesTheLedgerLacks(t *testing.T) {
	h, tasks := lanesHarness(t, func(w *Expander, ctx context.Context, task RemoteTask, dir string) (RemoteOutput, error) {
		return w.AnalyzeTask(ctx, task, dir)
	})
	runBound(t, h)

	if len(*tasks) == 0 {
		t.Fatal("nothing was sent for the lane that changed")
	}
	for _, task := range *tasks {
		if len(task.Queries) != 0 || len(task.Findings) == 0 {
			t.Errorf("%s/%s was sent %d graph queries and %d findings queries; want the findings lane only",
				task.Owner, task.Repo, len(task.Queries), len(task.Findings))
		}
	}
}

// A worker fetches by reference, so the commit can move after the lanes were chosen. A move to the
// same content needs nothing more; one to new content needs the graph lane the worker was not sent,
// and is tried again and planned anew rather than settled short.
func TestACommitThatMovedUnderAWorkerIsPlannedAgain(t *testing.T) {
	h, tasks := lanesHarness(t, func(w *Expander, ctx context.Context, task RemoteTask, dir string) (RemoteOutput, error) {
		out, err := w.AnalyzeTask(ctx, task, dir)
		out.Commit, out.Digest = "sha-moved", "content-changed"
		return out, err
	})
	stats := runBound(t, h)

	if len(*tasks) == 0 || stats.Failed != len(*tasks) {
		t.Errorf("stats %+v for %d tasks; want each one whose commit moved failed, to be retried", stats, len(*tasks))
	}
	var analyzed int
	if err := h.store.DB().QueryRow(`SELECT COUNT(*) FROM abom_query_run WHERE db_commit = 'sha-moved'`).Scan(&analyzed); err != nil {
		t.Fatal(err)
	}
	if analyzed != 0 {
		t.Errorf("%d runs recorded at the moved commit, which was never analyzed in full", analyzed)
	}
}

// A lock read by an earlier reader is read again after an upgrade, and that takes a fetch alone. A
// worker sent the commit for it builds no database and runs no query the ledger already holds.
func TestAWorkerSentOnlyToReadALockAgainBuildsNoDatabase(t *testing.T) {
	h, tasks := remoteHarness(t)
	h.files["gradle/actions"] = map[string]string{".github/workflows/actions.lock": "lockVersion: 0.0.3\n"}
	h.enqueue(item("gradle", "actions", "setup-gradle", 1))
	h.run(10)
	if _, err := h.store.DB().Exec(`UPDATE abom_lock_coverage SET reader = '' WHERE repository = 'gradle/actions'`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().Exec(`UPDATE abom_frontier SET status = 'pending' WHERE owner = 'gradle'`); err != nil {
		t.Fatal(err)
	}
	sent, built := len(*tasks), len(h.built)

	h.run(2)

	var reread []RemoteTask
	for _, task := range (*tasks)[sent:] {
		if task.Owner == "gradle" && task.Repo == "actions" {
			reread = append(reread, task)
		}
	}
	if len(reread) != 1 {
		t.Fatalf("gradle/actions was sent %d times after the upgrade; want once, to read its lock again", len(reread))
	}
	if len(reread[0].Queries) != 0 || len(reread[0].Findings) != 0 {
		t.Errorf("the lock re-read was sent %d graph and %d findings queries the ledger already holds",
			len(reread[0].Queries), len(reread[0].Findings))
	}
	for _, dir := range h.built[built:] {
		if strings.Contains(dir, "gradle") {
			t.Errorf("the worker built a database in %s to read a lock", dir)
		}
	}
	if covered, err := h.store.HasLockCoverage("gradle/actions", "sha-actions", lockfile.Reader); err != nil || !covered {
		t.Errorf("the lock is not read by the current reader afterwards: %v, %v", covered, err)
	}
}

// The SARIF a worker's analysis kept in the object store is recorded against the findings run it
// became, so the run says where its document is long after the attempt is gone.
func TestTheFindingsRunSaysWhereItsSarifIsKept(t *testing.T) {
	h, tasks := lanesHarness(t, func(w *Expander, ctx context.Context, task RemoteTask, dir string) (RemoteOutput, error) {
		out, err := w.AnalyzeTask(ctx, task, dir)
		if out.SarifPath != "" {
			out.Kept = []store.KeptObject{{Name: "findings.sarif", Key: "sarif/discovery/a1/findings.sarif", SHA256: "s1", Bytes: 10}}
		}
		return out, err
	})
	runBound(t, h)

	if len(*tasks) == 0 {
		t.Fatal("nothing was sent to a worker")
	}
	var key, runQuery string
	if err := h.store.DB().QueryRow(`SELECT k.object_key, r.query_id FROM abom_kept_object k
		JOIN abom_query_run r ON r.row_id = k.query_run_id WHERE r.repository = 'actions/checkout'`).Scan(&key, &runQuery); err != nil {
		t.Fatalf("the findings run records no kept document: %v", err)
	}
	if key != "sarif/discovery/a1/findings.sarif" {
		t.Errorf("the run says its SARIF is at %q, want where the worker's was kept", key)
	}
}
