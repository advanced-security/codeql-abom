package execution

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/regular"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// Worker runs one granted attempt, reading its grant and inputs and writing what it leaves only through
// its attestor, which holds every secret the attempt has: the worker holds none.
type Worker struct {
	Attestor Attestor
	Analyze  AnalyzeFunc
	// Test runs a query's tests; a worker without one refuses a test grant.
	Test TestFunc
	// Session runs an authoring session; a worker without one refuses a session grant.
	Session SessionFunc
	// Pack prepares the operator's pack unpacked at root before anything runs from it.
	Pack func(ctx context.Context, root string) error
	Dir  string
	// Private is a directory only this worker's container holds, for what the agent beside a session
	// must not read; empty is the system's temporary directory, which in a session's pod is.
	Private string
	// Cgroup is the cgroup v2 directory of the worker's container, whose counters hold what everything
	// in it spent, the CodeQL servers it keeps among them; empty is the container's own.
	Cgroup string
}

func (w *Worker) cgroup(file string) string {
	return filepath.Join(cmp.Or(w.Cgroup, "/sys/fs/cgroup"), file)
}

// cost is what the attempt begun at started spent since its container had spent cpu, or nothing where
// the cgroup could not be read: an unread counter is no measurement, not a measurement of nothing.
func (w *Worker) cost(started time.Time, spent telemetry.CPUReader, before float64) *Cost {
	after, ok := spent()
	peak, read := cgroupPeak(w.cgroup("memory.peak"))
	if !ok || !read || after < before {
		return nil
	}
	return &Cost{WallSeconds: time.Since(started).Seconds(), CPUSeconds: after - before, PeakRSSBytes: peak}
}

func (w *Worker) private() string {
	if w.Private != "" {
		return w.Private
	}
	return os.TempDir()
}

// Run has the attestor verify the grant and does exactly what it says. A grant that does not verify,
// has expired, or names another identity or key is refused before anything is fetched, and nothing is
// written.
func (w *Worker) Run(ctx context.Context) error {
	a := w.Attestor
	if a == nil {
		return errors.New("worker: no attestor holds the attempt's grant")
	}
	g, _, err := a.Grant(ctx)
	if err != nil {
		return err
	}
	dir := filepath.Join(w.Dir, g.Attempt)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	started := time.Now()
	spent := telemetry.CgroupCPU(w.cgroup("cpu.stat"))
	before, measured := spent()
	timeline := telemetry.NewCPUTimeline(spent)
	ctx = telemetry.WithTimeline(ctx, timeline)
	var r Result
	run := w.runAnalysis
	switch {
	case g.Session != nil:
		run = w.runSession
	case g.Test != nil:
		run = w.runTests
	}
	if err := run(ctx, a, g, dir, &r); err != nil {
		return err
	}
	if measured {
		r.Cost = w.cost(started, spent, before)
	}
	for _, s := range timeline.Stages() {
		r.Stages = append(r.Stages, Timing{Stage: s.Stage, Started: s.Start.UTC(), Seconds: s.End.Sub(s.Start).Seconds(),
			CPUSeconds: s.CPU})
	}
	if g.Session != nil {
		// A session stopped by its pod's SIGTERM still signs what it left, inside its grace period.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), finishing)
		defer cancel()
	}
	return a.Attest(ctx, r)
}

// runAnalysis runs an analysis grant, from the pack it binds when its findings queries live there.
func (w *Worker) runAnalysis(ctx context.Context, a Attestor, g Grant, dir string, r *Result) error {
	task := g.Task
	if g.PackSHA256 != "" {
		unpacking := time.Now()
		root, why := w.unpack(ctx, a, g.PackSHA256, dir)
		telemetry.Stage(ctx, workerPool, "unpack", unpacking, time.Now())
		if why != "" {
			r.Failure = &Failure{Kind: FailedRetryable, Why: why}
			return nil
		}
		task.Findings = slices.Clone(task.Findings)
		for _, q := range task.PackFindings {
			task.Findings = append(task.Findings, filepath.Join(root, filepath.FromSlash(q)))
		}
		task.PackFindings = nil
	}
	out, err := w.Analyze(ctx, task, dir)
	if err != nil {
		r.Failure = classify(err)
		return nil
	}
	uploading := time.Now()
	defer func() { telemetry.Stage(ctx, workerPool, "upload", uploading, time.Now()) }()
	return upload(ctx, a, out, r)
}

// workerPool labels what a worker measures in its own process, which nothing scrapes: the coordinator
// observes the stages the worker signs, under its own pool.
const workerPool = "worker"

// runTests runs a test grant: on the pack it binds and no other, then uploads the result and what
// the run left in each granted test's directory.
func (w *Worker) runTests(ctx context.Context, a Attestor, g Grant, dir string, r *Result) error {
	refuse := func(why string) error {
		r.Failure = &Failure{Kind: FailedRetryable, Why: why}
		return nil
	}
	if w.Test == nil {
		return errors.New("worker: this worker runs no tests")
	}
	for _, t := range g.Test.Tests {
		if !regular.Plain(t) {
			return refuse(fmt.Sprintf("test %q is not a plain relative name", t))
		}
	}
	root, why := w.unpack(ctx, a, g.Test.PackSHA256, dir)
	if why != "" {
		return refuse(why)
	}
	var tests []string
	for _, t := range g.Test.Tests {
		tests = append(tests, filepath.Join(root, filepath.FromSlash(t)))
	}
	result, err := w.Test(ctx, root, tests)
	if err != nil {
		return refuse(err.Error())
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return err
	}
	if err := a.Output(ctx, Output{Name: testResultName, Kind: KindTestResult}, encoded); err != nil {
		return err
	}
	pack, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = pack.Close() }()
	for _, d := range leftIn(root, g.Test.Tests) {
		if err := putLeftIn(ctx, a, pack, d); err != nil {
			return err
		}
	}
	return nil
}

// unpack reads the pack a grant binds by digest and prepares it under dir, answering why not.
func (w *Worker) unpack(ctx context.Context, a Attestor, want, dir string) (string, string) {
	root := filepath.Join(dir, "pack")
	return root, w.unpackAt(ctx, a, want, root)
}

// unpackAt reads the pack a grant binds by digest and prepares it at root, answering why not.
func (w *Worker) unpackAt(ctx context.Context, a Attestor, want, root string) string {
	body, err := a.Input(ctx, Input{Kind: InputPack, SHA256: want})
	if err != nil {
		return "reading the pack: " + err.Error()
	}
	if err := untarGz(body, root, packLimit); err != nil {
		return "unpacking the pack: " + err.Error()
	}
	if w.Pack != nil {
		if err := w.Pack(ctx, root); err != nil {
			return "preparing the pack: " + err.Error()
		}
	}
	return ""
}

// putFile uploads the file at file as one output.
func putFile(ctx context.Context, a Attestor, name, kind, queryID, file string) error {
	body, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return a.Output(ctx, Output{Name: name, Kind: kind, QueryID: queryID}, body)
}

func upload(ctx context.Context, a Attestor, out expand.RemoteOutput, r *Result) error {
	r.Commit, r.Ref, r.Digest = out.Commit, out.Ref, out.Digest
	put := func(name, kind, queryID, file string) error { return putFile(ctx, a, name, kind, queryID, file) }
	if out.ResultPath != "" {
		if err := put("results/"+safe(out.ResultQueryID)+".json", KindEdges, out.ResultQueryID, out.ResultPath); err != nil {
			return err
		}
	}
	for id, file := range out.Extra {
		if err := put("results/"+safe(id)+".json", KindExtra, id, file); err != nil {
			return err
		}
	}
	if out.SarifPath != "" {
		if err := put(sarifName, KindSarif, "", out.SarifPath); err != nil {
			return err
		}
	}
	if out.LockTree == "" {
		return nil
	}
	return filepath.WalkDir(out.LockTree, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(out.LockTree, p)
		if err != nil {
			return err
		}
		return put("lock/"+filepath.ToSlash(rel), KindLock, "", p)
	})
}

// putLeftIn uploads each .actual and test database a run left directly in the directory test, a slash
// path within pack, each read through no link and from nothing but a regular file.
func putLeftIn(ctx context.Context, a Attestor, pack *os.Root, test string) error {
	entries, err := fs.ReadDir(pack.FS(), test)
	if err != nil {
		return err
	}
	for _, e := range entries {
		rel := path.Join(test, e.Name())
		var o Output
		var body []byte
		switch {
		case e.Type().IsRegular() && leftBeside(KindActual, rel, test):
			o = Output{Name: pathName(KindActual, rel), Kind: KindActual}
			body, err = regular.ReadIn(pack, rel, maxObject)
		case e.IsDir() && leftBeside(KindTestDatabase, rel, test):
			var files []string
			if _, files, err = packFiles(pack, rel, false); err == nil {
				o = Output{Name: pathName(KindTestDatabase, rel), Kind: KindTestDatabase}
				body, err = archiveIn(pack, rel, files, databaseLimit)
			}
		default:
			continue
		}
		if err != nil {
			return err
		}
		if err := a.Output(ctx, o, body); err != nil {
			return err
		}
	}
	return nil
}

func safe(id string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, id)
}
