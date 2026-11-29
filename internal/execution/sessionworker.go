package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/regular"
)

// SessionRead is what a worker hands the session it runs: the snapshot, and where it unpacked each
// draft database, by repository, in a directory the agent beside it does not share.
type SessionRead struct {
	Snapshot  []byte
	Databases map[string]string
}

// SessionFunc runs a granted session over the pack unpacked at t.Workspace, reading in. It hands report
// what the session keeps, as JSON, a run at a time as it keeps it; report answers once the report is
// written where the coordinator reads it.
type SessionFunc func(ctx context.Context, t SessionTask, in SessionRead, report func(body []byte) error) (SessionOutcome, error)

// SessionOutcome is what a session says beside the files it changed: the test directory it was bound
// to, a slash path relative to the pack, empty if never bound, beside which its test runs left what
// they leave.
type SessionOutcome struct {
	Tests string
}

// finishing is how long a worker has, once its session ends, to upload what the session left and sign
// its result: inside the grace period its pod is given when it is stopped.
const finishing = 45 * time.Second

// maxChanged bounds the files one session may leave changed, each uploaded as its own output: a
// session changes a query, its help and its tests.
const maxChanged = 1000

// reporter hands a session's reports to its attestor, which signs each as the one after the last, and
// remembers where the chain has reached.
type reporter struct {
	a Attestor

	mu   sync.Mutex
	seq  int64
	head string
}

// send has body signed as the session's next report and written where the coordinator reads it,
// answering once it is written: a decision is reported this way before the call it decides runs.
func (p *reporter) send(ctx context.Context, body []byte) error {
	seq, head, err := p.a.Report(ctx, body)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq, p.head = seq, head
	return nil
}

// last is how many reports were written, and the digest of the last.
func (p *reporter) last() (int64, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seq, p.head
}

// runSession runs a session grant on the snapshot and pack it binds, unpacked where it says, reporting
// what the session keeps as it keeps it, then uploads each file it changed and what its test runs left,
// whether it finished or was stopped.
//
// The agent beside the worker shares the pack and can still write once the session has ended, so
// nothing the session left is read through a link, from anything but a regular file, or beyond the
// pack's bound, and what is uploaded is exactly what the manifest names.
func (w *Worker) runSession(ctx context.Context, a Attestor, g Grant, _ string, r *Result) error {
	refuse := func(why string) error {
		r.Failure = &Failure{Kind: FailedRetryable, Why: why}
		return nil
	}
	if w.Session == nil {
		return errors.New("worker: this worker runs no authoring sessions")
	}
	t := *g.Session
	if !filepath.IsAbs(t.Workspace) {
		return refuse(fmt.Sprintf("the workspace %q is not an absolute path", t.Workspace))
	}
	snapshot, err := a.Input(ctx, Input{Kind: InputSnapshot, SHA256: t.SnapshotSHA256})
	if err != nil {
		return refuse("reading the snapshot: " + err.Error())
	}
	defer os.RemoveAll(filepath.Join(w.private(), g.Attempt))
	if why := w.share(ctx, a, g, t); why != "" {
		return refuse(why)
	}
	databases, why := w.draftDatabases(ctx, a, g, t)
	if why != "" {
		return refuse(why)
	}
	pack, err := os.OpenRoot(t.Workspace)
	if err != nil {
		return err
	}
	defer func() { _ = pack.Close() }()
	// Read once the pack is prepared, so preparing it is not taken for the session's work.
	before, err := packDigests(pack)
	if err != nil {
		return err
	}
	reports := &reporter{a: a}
	outcome, err := w.Session(ctx, t, SessionRead{Snapshot: snapshot, Databases: databases},
		func(body []byte) error { return reports.send(ctx, body) })
	if err != nil {
		return refuse(err.Error())
	}
	// Stopped or not, what the session left is uploaded, inside the time its pod gives it to.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishing)
	defer cancel()
	after, err := packDigests(pack)
	if err != nil {
		return refuse("reading what the session left: " + err.Error())
	}
	m := SessionManifest{Tests: outcome.Tests, Changed: changes(before, after)}
	m.Reports, m.Head = reports.last()
	if len(m.Changed) > maxChanged {
		return refuse(fmt.Sprintf("the session left %d files changed, more than %d", len(m.Changed), maxChanged))
	}
	files, err := readLeft(pack, m.Changed, packLimit)
	if err != nil {
		return refuse("reading what the session left: " + err.Error())
	}
	for _, c := range m.Changed {
		if c.After == "" {
			continue
		}
		if err := a.Output(ctx, Output{Name: pathName(KindFile, c.Path), Kind: KindFile}, files[c.Path]); err != nil {
			return err
		}
	}
	if m.Tests != "" && regular.Plain(m.Tests) {
		if err := putLeftIn(ctx, a, pack, m.Tests); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return refuse("reading what the session's tests left: " + err.Error())
		}
	}
	manifest, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return a.Output(ctx, Output{Name: manifestName, Kind: KindManifest}, manifest)
}

// share prepares the pack a session's grant binds where the agent beside the worker cannot write, and
// only then unpacks what preparing it made at t.Workspace, which the agent shares, answering why not.
// Preparing a pack runs the CLI over the pack's own files, and the CLI quotes a file it cannot read as
// the file it should be: a link the agent planted to the worker's key would be quoted whole.
func (w *Worker) share(ctx context.Context, a Attestor, g Grant, t SessionTask) string {
	private := filepath.Join(w.private(), g.Attempt, "pack")
	if why := w.unpackAt(ctx, a, t.PackSHA256, private); why != "" {
		return why
	}
	prepared, err := packBundle(private)
	if err != nil {
		return "reading the prepared pack: " + err.Error()
	}
	if err := untarGz(prepared, t.Workspace, packLimit); err != nil {
		return "unpacking the pack: " + err.Error()
	}
	return ""
}

// draftDatabases reads each database a draft's grant binds by digest and unpacks it where the agent does
// not read, answering where each is by repository, or why not.
func (w *Worker) draftDatabases(ctx context.Context, a Attestor, g Grant, t SessionTask) (map[string]string, string) {
	if len(t.Databases) == 0 {
		return nil, ""
	}
	out := map[string]string{}
	for repository, sum := range t.Databases {
		if !regular.Plain(sum) {
			return nil, fmt.Sprintf("the database granted for %s is not named by a digest", repository)
		}
		body, err := a.Input(ctx, Input{Kind: InputDatabase, SHA256: sum})
		if err != nil {
			return nil, fmt.Sprintf("reading %s's database: %v", repository, err)
		}
		dir := filepath.Join(w.private(), g.Attempt, "databases", sum)
		if _, err := os.Stat(dir); err != nil {
			if err := untarGz(body, dir, databaseLimit); err != nil {
				return nil, fmt.Sprintf("unpacking %s's database: %v", repository, err)
			}
		}
		out[repository] = dir
	}
	return out, ""
}

// packDigests is the digest of each file of the pack a session can have written, by slash path: what
// a run leaves, caches, links and anything but a regular file are not, and a pack holding more than
// its bound is refused.
func packDigests(pack *os.Root) (map[string]string, error) {
	_, files, err := packFiles(pack, ".", false)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var size int64
	for _, p := range files {
		if err := func() error {
			f, err := regular.OpenIn(pack, filepath.FromSlash(p))
			if err != nil {
				return err
			}
			defer f.Close()
			h := sha256.New()
			n, err := io.Copy(h, io.LimitReader(f, packLimit-size+1))
			if err != nil {
				return err
			}
			if size += n; size > packLimit {
				return fmt.Errorf("the pack holds more than %d MB", packLimit>>20)
			}
			out[p] = hex.EncodeToString(h.Sum(nil))
			return nil
		}(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// readLeft reads each file changed names as left, from pack as openRegular opens it, each exactly what
// its digest says the session left, and all of them within limit.
func readLeft(pack *os.Root, changed []Changed, limit int64) (map[string][]byte, error) {
	out := map[string][]byte{}
	var size int64
	for _, c := range changed {
		if c.After == "" {
			continue
		}
		body, err := regular.ReadIn(pack, c.Path, limit-size)
		if err != nil {
			return nil, err
		}
		if digest(body) != c.After {
			return nil, fmt.Errorf("%s changed after the session ended, so what it left cannot be told", c.Path)
		}
		size += int64(len(body))
		out[c.Path] = body
	}
	return out, nil
}

// changes are the files whose digest differs between before and after, in path order.
func changes(before, after map[string]string) []Changed {
	paths := make([]string, 0, len(before)+len(after))
	for p := range before {
		paths = append(paths, p)
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	out := []Changed{}
	for _, p := range paths {
		if before[p] != after[p] {
			out = append(out, Changed{Path: p, Before: before[p], After: after[p]})
		}
	}
	return out
}
