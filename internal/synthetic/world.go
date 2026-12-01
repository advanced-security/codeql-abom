package synthetic

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// World is a synthetic enterprise: organizations of repositories whose workflows use actions that
// synthetic publishers release, each repository a history of commits. Everything about it follows
// from its seed, its size, its profile and its pool, so two processes given those agree on every byte.
type World struct {
	ID      string
	Seed    uint64
	Size    int
	Profile Profile
	Pool    *Pool

	orgs       []orgShare
	publishers []*Publisher
	byOriginal map[string]*Publisher
	byName     map[string]*Repo
	shared     []*Repo
	nodeLeaves []*Publisher

	mu        sync.Mutex
	published map[string][]string
	// renders counts workflows and actions rendered, which is most of what a history costs.
	renders atomic.Int64
}

type orgShare struct {
	name  string
	id    int64
	count int
}

// Repository kinds.
const (
	KindConsumer  = "consumer"
	KindShared    = "shared"
	KindPublisher = "publisher"
)

// Repo is one repository of a world.
type Repo struct {
	w          *World
	Owner      string
	Name       string
	Kind       string
	ID         int64
	OwnerID    int64
	Created    time.Time
	Visibility string
	Archived   bool
	Fork       bool
	Empty      bool
	// CodeSecurity is a private or internal repository licensed for code scanning.
	CodeSecurity bool
	// DefaultSetup is code scanning's default setup configured, analyzing SetupLanguages; where it
	// is not, SetupLanguages is what GitHub would analyze if it were.
	DefaultSetup     bool
	SetupLanguages   []string
	ProtectedDefault bool
	publisher        *Publisher
}

// FullName is owner/name.
func (r *Repo) FullName() string { return r.Owner + "/" + r.Name }

// Publisher is a repository releasing actions and reusable workflows that a world's workflows use.
type Publisher struct {
	*Repo
	// Original is the repository in the pool it stands in for.
	Original string
	// Paths are the actions and workflows it publishes, "" being its root action.
	Paths    []string
	Releases []Release
	using    string
	rank     int
}

// Release is one version a publisher tagged.
type Release struct {
	Major, Minor, Patch int
	At                  time.Time
}

func (r Release) Tag() string { return fmt.Sprintf("v%d.%d.%d", r.Major, r.Minor, r.Patch) }

// New draws a world of size consumer repositories.
func New(seed uint64, size int, p Profile, pool *Pool) (*World, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	if size < 1 {
		return nil, fmt.Errorf("a world needs at least one repository, not %d", size)
	}
	profile, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	id := sha256.New()
	fmt.Fprintf(id, "%d\x00%d\x00%d\x00%s\x00%s", Generation, seed, size, profile, pool.Digest)
	w := &World{ID: "w-" + hex.EncodeToString(id.Sum(nil))[:12], Seed: seed, Size: size, Profile: p, Pool: pool,
		byOriginal: map[string]*Publisher{}, byName: map[string]*Repo{}, published: map[string][]string{}}
	w.split()
	w.publish()
	return w, nil
}

// rng is the world's stream for one purpose: the same purpose always draws the same numbers.
func (w *World) rng(parts ...string) *rand.Rand {
	h := fnv.New64a()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return rand.New(rand.NewPCG(w.Seed, h.Sum64()))
}

// split shares the world's repositories between its organizations by weight.
func (w *World) split() {
	total := 0.0
	for _, o := range w.Profile.Orgs {
		total += o.Weight
	}
	left := w.Size
	for i, o := range w.Profile.Orgs {
		n := int(math.Round(float64(w.Size) * o.Weight / total))
		if i == len(w.Profile.Orgs)-1 || n > left {
			n = left
		}
		left -= n
		w.orgs = append(w.orgs, orgShare{name: o.Name, id: int64(1000 + i), count: n})
		if w.Profile.SharedRepos {
			for j, name := range []string{"ci-workflows", "ci-actions"} {
				r := &Repo{w: w, Owner: o.Name, Name: name, Kind: KindShared, ID: int64(900_000 + 10*i + j),
					OwnerID: int64(1000 + i), Created: w.Profile.Anchor.AddDate(0, 0, -w.Profile.HistoryDays-30),
					Visibility: "internal", CodeSecurity: true, SetupLanguages: []string{"actions"}}
				w.shared = append(w.shared, r)
				w.byName[strings.ToLower(r.FullName())] = r
			}
		}
	}
}

// Orgs are the organizations under study, in order.
func (w *World) Orgs() []string {
	out := make([]string, len(w.orgs))
	for i, o := range w.orgs {
		out[i] = o.name
	}
	return out
}

// OwnerID is an account's numeric id, or false for one the world does not hold.
func (w *World) OwnerID(owner string) (int64, bool) {
	for _, o := range w.orgs {
		if strings.EqualFold(o.name, owner) {
			return o.id, true
		}
	}
	for _, p := range w.publishers {
		if strings.EqualFold(p.Owner, owner) {
			return p.OwnerID, true
		}
	}
	return 0, false
}

var (
	teams = []string{"payments", "identity", "search", "billing", "platform", "mobile", "data", "infra", "web",
		"growth", "security", "checkout", "catalog", "ledger", "notify", "edge", "media", "ml", "ops", "partner"}
	parts = []string{"api", "service", "worker", "ui", "sdk", "cli", "pipeline", "gateway", "jobs", "lib",
		"infra", "docs", "tools", "proxy", "store", "sync", "agent", "portal", "schema", "deploy"}
)

func consumerName(i int) string {
	return fmt.Sprintf("%s-%s-%05d", teams[i%len(teams)], parts[(i/len(teams))%len(parts)], i)
}

// Repositories are an organization's repositories in index order, its shared ones first.
func (w *World) Repositories(owner string) []*Repo {
	var out []*Repo
	for _, r := range w.shared {
		if strings.EqualFold(r.Owner, owner) {
			out = append(out, r)
		}
	}
	for oi, o := range w.orgs {
		if !strings.EqualFold(o.name, owner) {
			continue
		}
		for i := range o.count {
			out = append(out, w.consumer(oi, i))
		}
	}
	for _, p := range w.publishers {
		if strings.EqualFold(p.Owner, owner) {
			out = append(out, p.Repo)
		}
	}
	return out
}

// Repo is the repository full names, or false where the world holds none.
func (w *World) Repo(full string) (*Repo, bool) {
	if r, ok := w.byName[strings.ToLower(full)]; ok {
		return r, true
	}
	owner, name, ok := strings.Cut(full, "/")
	if !ok {
		return nil, false
	}
	n := strings.LastIndexByte(name, '-')
	i, err := strconv.Atoi(name[n+1:])
	if n < 0 || err != nil {
		return nil, false
	}
	for oi, o := range w.orgs {
		if strings.EqualFold(o.name, owner) && i >= 0 && i < o.count && consumerName(i) == strings.ToLower(name) {
			return w.consumer(oi, i), true
		}
	}
	return nil, false
}

func (w *World) consumer(org, i int) *Repo {
	o := w.orgs[org]
	rng := w.rng("repo", o.name, strconv.Itoa(i))
	// Older repositories are fewer: an organization grows.
	age := time.Duration(math.Sqrt(rng.Float64()) * float64(w.Profile.HistoryDays) * 24 * float64(time.Hour))
	r := &Repo{w: w, Owner: o.name, Name: consumerName(i), Kind: KindConsumer,
		ID: int64(10_000_000*(org+1) + i), OwnerID: o.id, Created: w.Profile.Anchor.Add(-age).Truncate(time.Second),
		Visibility: weighted(rng, w.Profile.Visibility)}
	r.Archived = rng.Float64() < w.Profile.Archived
	r.Fork = rng.Float64() < w.Profile.Fork
	r.Empty = rng.Float64() < w.Profile.Empty
	r.CodeSecurity = r.Visibility != "public" && rng.Float64() < w.Profile.CodeSecurity
	lang, configured, actions, protected := sourceLanguages[rng.IntN(len(sourceLanguages))], rng.Float64(),
		rng.Float64(), rng.Float64()
	r.SetupLanguages = []string{}
	if !r.Empty {
		r.DefaultSetup = (r.Visibility == "public" || r.CodeSecurity) && configured < w.Profile.DefaultSetup
		r.SetupLanguages = append(r.SetupLanguages, lang)
		if !r.DefaultSetup || actions < w.Profile.DefaultSetupActions {
			r.SetupLanguages = append(r.SetupLanguages, "actions")
		}
		slices.Sort(r.SetupLanguages)
		r.ProtectedDefault = protected < w.Profile.ProtectedDefault
	}
	return r
}

// sourceLanguages are what a repository's source is written in, as default setup names them.
var sourceLanguages = []string{"csharp", "go", "java-kotlin", "javascript-typescript", "python", "ruby"}

// publish makes a publisher of every repository the pool uses, with the releases it tagged before
// any repository under study was created.
func (w *World) publish() {
	start := w.Profile.Anchor.AddDate(0, 0, -w.Profile.HistoryDays-400)
	for rank, original := range w.Pool.Remote {
		owner, name, _ := strings.Cut(original, "/")
		rng := w.rng("publisher", original)
		p := &Publisher{Original: original, rank: rank, Repo: &Repo{w: w, Owner: Owner + strings.ToLower(owner),
			Name: strings.ToLower(name), Kind: KindPublisher, ID: int64(500_000 + rank),
			OwnerID: int64(2000 + rank), Created: start, Visibility: "public"}}
		p.publisher = p
		p.Paths = append([]string{""}, w.Pool.Subpaths[original]...)
		p.Paths = slices.Compact(p.Paths)
		if t, ok := w.Pool.rootActions[strings.ToLower(original)]; ok {
			p.using = t.Using
		} else {
			p.using = weighted(rng, map[string]float64{"node": 0.7, "composite": 0.2, "docker": 0.1})
		}
		at := start.Add(time.Duration(rng.IntN(90*24)) * time.Hour)
		majors := 1 + rng.IntN(5)
		for m := 1; m <= majors; m++ {
			for minor := range 1 + rng.IntN(4) {
				for patch := range 1 + rng.IntN(3) {
					p.Releases = append(p.Releases, Release{Major: m, Minor: minor, Patch: patch, At: at})
					at = at.Add(time.Duration(24+rng.IntN(20*24)) * time.Hour)
				}
			}
		}
		w.publishers = append(w.publishers, p)
		w.byOriginal[strings.ToLower(original)] = p
		w.byName[strings.ToLower(p.FullName())] = p.Repo
		if p.using == "node" {
			w.nodeLeaves = append(w.nodeLeaves, p)
		}
	}
	// A reference that would close a cycle is pointed at a leaf instead, so there is always one.
	noop := &Publisher{Original: "abom/noop", rank: len(w.publishers), using: "node", Paths: []string{""},
		Releases: []Release{{Major: 1, At: start}},
		Repo: &Repo{w: w, Owner: Owner + "abom", Name: "noop", Kind: KindPublisher,
			ID: int64(500_000 + len(w.publishers)), OwnerID: 1999, Created: start, Visibility: "public"}}
	noop.publisher = noop
	w.publishers = append(w.publishers, noop)
	w.byName[strings.ToLower(noop.FullName())] = noop.Repo
	w.nodeLeaves = append(w.nodeLeaves, noop)
}

// Publishers are the world's publishers, most used first.
func (w *World) Publishers() []*Publisher { return w.publishers }

// weighted draws a key by weight, in a fixed order so the draw is the same everywhere.
func weighted(rng *rand.Rand, weights map[string]float64) string {
	keys := make([]string, 0, len(weights))
	total := 0.0
	for k, v := range weights {
		if v > 0 {
			keys = append(keys, k)
			total += v
		}
	}
	slices.Sort(keys)
	x := rng.Float64() * total
	for _, k := range keys {
		if x < weights[k] {
			return k
		}
		x -= weights[k]
	}
	if len(keys) == 0 {
		return ""
	}
	return keys[len(keys)-1]
}

// geometric draws a count at least min with the given mean.
func geometric(rng *rand.Rand, mean float64, minimum int) int {
	extra := mean - float64(minimum)
	if extra <= 0 {
		return minimum
	}
	p := 1 / (extra + 1)
	return minimum + int(math.Floor(math.Log(1-rng.Float64())/math.Log(1-p)))
}
