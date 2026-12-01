// Package synthetictest draws synthetic worlds for tests from the repository's own template pool.
package synthetictest

import (
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

var (
	once    sync.Once
	pool    *synthetic.Pool
	poolErr error
)

// Corpus is the directory of templates every test world is drawn from.
func Corpus() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "testdata", "corpus")
}

// Pool is the corpus's template pool, read once for every test.
func Pool(t testing.TB) *synthetic.Pool {
	t.Helper()
	once.Do(func() { pool, poolErr = synthetic.LoadPool(Corpus()) })
	if poolErr != nil {
		t.Fatal(poolErr)
	}
	return pool
}

// World draws a world of size repositories across orgs, the default profile's own where none are named.
func World(t testing.TB, seed uint64, size int, orgs ...string) *synthetic.World {
	t.Helper()
	profile := synthetic.DefaultProfile()
	if len(orgs) > 0 {
		profile.Orgs = nil
		for _, o := range orgs {
			profile.Orgs = append(profile.Orgs, synthetic.OrgProfile{Name: o, Weight: 1})
		}
	}
	w, err := synthetic.New(seed, size, profile, Pool(t))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// WithCommits are the repositories of w's first organization holding at least n commits, in the
// order it lists them.
func WithCommits(w *synthetic.World, n int) []*synthetic.Repo {
	var out []*synthetic.Repo
	for _, r := range w.Repositories(w.Orgs()[0]) {
		if len(r.Times()) >= n {
			out = append(out, r)
		}
	}
	return out
}
