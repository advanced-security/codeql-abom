package simgithub

import (
	"fmt"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// Use is one relationship ABOM draws, from a workflow or action to what it names, both keyed as ABOM
// keys a node but without a version: ABOM's drawing splits a node by version or not by how many are
// in use, so the versions are compared as what each relationship names instead.
type Use struct{ From, To string }

// Tally is how often a relationship is written, and the versions it names, as written and sorted: a
// Git ref is case-sensitive, so one in another case is another ref.
type Tally struct {
	Count int      `json:"count"`
	Refs  []string `json:"refs"`
}

func (t Tally) equal(o Tally) bool { return t.Count == o.Count && slices.Equal(t.Refs, o.Refs) }

func (t *Tally) add(n int, refs ...string) {
	t.Count += n
	for _, r := range refs {
		if r != "" && !slices.Contains(t.Refs, r) {
			t.Refs = append(t.Refs, r)
		}
	}
	slices.Sort(t.Refs)
}

// expected is every relationship ABOM draws for repo as the world holds it at now, or at commit sha
// where one is named, and the references it does not judge: those GitHub rejects, which a workflow
// may still hold, as written and before any ref. What ABOM draws for one says how ABOM treats a
// broken reference, not whether the crawl read the world.
func expected(repo *synthetic.Repo, now time.Time, sha string) (map[Use]Tally, map[string]bool, error) {
	out, unjudged := map[Use]Tally{}, map[string]bool{}
	head := synthetic.Head(repo.Times(), now)
	if head < 0 && sha == "" {
		return out, unjudged, nil
	}
	h, err := repo.History()
	if err != nil {
		return nil, nil, fmt.Errorf("rendering failed: %w", err)
	}
	if sha != "" {
		_, ids := synthetic.IDs(h)
		if head = slices.Index(ids, strings.ToLower(sha)); head < 0 {
			return nil, nil, fmt.Errorf("analyzed at %s, a commit the world never held", sha)
		}
	}
	name := strings.ToLower(repo.FullName())
	for _, u := range h[head].Uses {
		to, ref, ok := keyOf(name, u.Target)
		if !ok {
			raw := strings.ToLower(u.Target)
			before, _, _ := strings.Cut(raw, "@")
			unjudged[raw], unjudged[before] = true, true
			// Named as ABOM keys it, which a valid reference to the same file may share.
			if local, self := repositoryRelative(name, u.Target); self {
				unjudged[local] = true
			}
			continue
		}
		use := Use{From: fromKey(name, u.Path), To: to}
		t := out[use]
		t.add(1, ref)
		out[use] = t
	}
	for use := range out {
		if unjudged[use.To] {
			delete(out, use)
		}
	}
	return out, unjudged, nil
}

// fromKey is the component a file is: a workflow by its path, an action by its directory.
func fromKey(repo, file string) string {
	file = strings.ToLower(file)
	if strings.HasPrefix(file, ".github/workflows/") {
		return repo + "/" + file
	}
	if dir := path.Dir(file); dir != "." {
		return repo + "/" + dir
	}
	return repo
}

// keyOf is the node a reference names, without its version, and the version, or false for a
// reference GitHub rejects. An image is compared by its whole name, tag and all.
func keyOf(repo, target string) (key, ref string, ok bool) {
	if strings.HasPrefix(target, "docker://") {
		return strings.ToLower(target), "", true
	}
	// `$/` is GitHub's self reference, the repository's own as `./` is.
	if local, self := repositoryRelative(repo, target); self {
		// Neither carries a version: GitHub rejects one that names one.
		if strings.Contains(target, "@") {
			return "", "", false
		}
		return local, "", true
	}
	named, sub, ref, found := synthetic.Reference(target)
	if !found || ref == "" {
		return "", "", false
	}
	key = named
	if sub != "" {
		key += "/" + strings.ToLower(sub)
	}
	return key, ref, true
}

// repositoryRelative is the node a `./` or `$/` reference names in repo, `$/` being GitHub's self
// reference and the repository's own as `./` is, with any version cut off.
func repositoryRelative(repo, target string) (string, bool) {
	for _, self := range []string{"./", "$/"} {
		if local, found := strings.CutPrefix(target, self); found {
			local, _, _ = strings.Cut(local, "@")
			if local = strings.Trim(local, "/"); local == "" {
				return repo, true
			}
			return repo + "/" + strings.ToLower(local), true
		}
	}
	return "", false
}

// baseOf is a drawn node's key without the version ABOM's drawing may have split it by.
func baseOf(key string) string {
	if strings.HasPrefix(key, "docker://") {
		return key
	}
	base, _, _ := strings.Cut(key, "@")
	return base
}

// Discrepancy is one edge ABOM drew a different number of times than the world writes it.
type Discrepancy struct {
	Repository string `json:"repository"`
	Use        Use    `json:"use"`
	Want       Tally  `json:"want"`
	Got        Tally  `json:"got"`
}

func (d Discrepancy) String() string {
	return fmt.Sprintf("%s: %s -> %s: the world writes it %d times at %v, ABOM drew it %d at %v", d.Repository,
		d.Use.From, d.Use.To, d.Want.Count, d.Want.Refs, d.Got.Count, d.Got.Refs)
}

// Report is a crawl checked against the world: every repository ABOM read, compared edge for edge,
// and every one it may read and did not.
type Report struct {
	World         string        `json:"world"`
	Compared      int           `json:"compared"`
	Matching      int           `json:"matching"`
	Discrepancies []Discrepancy `json:"discrepancies"`
	Unread        []string      `json:"unread"`
	// Unjudged counts the edges to references GitHub rejects, which neither side is held to.
	Unjudged int `json:"unjudged"`
}

// Compare checks the graph ABOM drew against what the world holds: each repository at the commit
// analyzed names for it, by full name, and at now where it names none.
func Compare(w *synthetic.World, g store.Graph, now time.Time, analyzed map[string]string) Report {
	drawn := drawnUses(g)
	at := make(map[string]string, len(analyzed))
	for repo, sha := range analyzed {
		at[strings.ToLower(repo)] = sha
	}
	var repos []*synthetic.Repo
	for _, org := range w.Orgs() {
		repos = append(repos, w.Repositories(org)...)
	}
	outcomes := make([]outcome, len(repos))
	var wg sync.WaitGroup
	next := make(chan int)
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for i := range next {
				outcomes[i] = compareOne(repos[i], drawn, now, at[strings.ToLower(repos[i].FullName())])
			}
		})
	}
	for i := range repos {
		next <- i
	}
	close(next)
	wg.Wait()
	report := Report{World: w.ID, Discrepancies: []Discrepancy{}, Unread: []string{}}
	for i, o := range outcomes {
		switch {
		case o.unread:
			report.Unread = append(report.Unread, repos[i].FullName())
		case o.compared:
			report.Compared++
			report.Unjudged += o.unjudged
			if len(o.discrepancies) == 0 {
				report.Matching++
			}
			report.Discrepancies = append(report.Discrepancies, o.discrepancies...)
		}
	}
	return report
}

// outcome is one repository checked: never read, or compared with what was drawn otherwise.
type outcome struct {
	unread        bool
	compared      bool
	unjudged      int
	discrepancies []Discrepancy
}

func compareOne(r *synthetic.Repo, drawn map[string]map[Use]Tally, now time.Time, sha string) (o outcome) {
	want, unjudged, err := expected(r, now, sha)
	if err != nil {
		o.compared = true
		o.discrepancies = []Discrepancy{{Repository: r.FullName(), Use: Use{From: err.Error()}}}
		return o
	}
	got, read := drawn[strings.ToLower(r.FullName())]
	if !read {
		o.unread = len(want) > 0 && !r.Empty && !r.Archived && (r.Visibility == "public" || r.CodeSecurity)
		return o
	}
	o.compared = true
	for u, t := range got {
		if unjudged[u.To] {
			o.unjudged += t.Count
		}
	}
	for u, t := range want {
		if d := got[u]; !d.equal(t) {
			o.discrepancies = append(o.discrepancies, Discrepancy{Repository: r.FullName(), Use: u, Want: t, Got: d})
		}
	}
	for u, t := range got {
		if _, written := want[u]; !written && !unjudged[u.To] {
			o.discrepancies = append(o.discrepancies, Discrepancy{Repository: r.FullName(), Use: u, Got: t})
		}
	}
	slices.SortFunc(o.discrepancies, func(a, b Discrepancy) int {
		return strings.Compare(a.Use.From+"\x00"+a.Use.To, b.Use.From+"\x00"+b.Use.To)
	})
	return o
}

// drawnUses is, for every repository ABOM read, the relationships its components draw.
func drawnUses(g store.Graph) map[string]map[Use]Tally {
	contains := map[string][]string{}
	from := map[string][]store.GraphEdge{}
	for _, e := range g.Edges {
		switch e.Kind {
		case "repo-contains":
			if repo, ok := strings.CutPrefix(e.Source, "repo:"); ok {
				contains[strings.ToLower(repo)] = append(contains[strings.ToLower(repo)], strings.ToLower(e.Target))
			}
		case "org-contains":
		default:
			from[strings.ToLower(e.Source)] = append(from[strings.ToLower(e.Source)], e)
		}
	}
	out := make(map[string]map[Use]Tally, len(contains))
	for repo, components := range contains {
		drawnPlain := map[string]bool{}
		for _, c := range components {
			drawnPlain[c] = baseOf(c) == c
		}
		uses := map[Use]Tally{}
		for _, c := range components {
			// A component drawn only at the version its callers name, as a reusable workflow every caller
			// names at `@main` is, is that component. Drawn plain as well, the version is its analysis at
			// another reference, and the repository is judged at the one commit it was analyzed at.
			component := c
			if base := baseOf(c); base != c {
				if drawnPlain[base] {
					continue
				}
				component = base
			}
			for _, e := range from[c] {
				use := Use{From: component, To: baseOf(strings.ToLower(e.Target))}
				t := uses[use]
				refs := e.Refs
				if strings.HasPrefix(use.To, "docker://") {
					refs = nil
				}
				t.add(e.Count, refs...)
				uses[use] = t
			}
		}
		out[repo] = uses
	}
	return out
}
