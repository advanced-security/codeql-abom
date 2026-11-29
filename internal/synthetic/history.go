package synthetic

import (
	"bytes"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"math/rand/v2"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Use is one reference a workflow or action makes, exactly as written: the ground truth a crawl of
// the world is measured against. Dynamic references are written and never resolved.
type Use struct {
	Path   string `json:"path"`
	Target string `json:"target"`
}

// Rendered is one commit of a repository as it is served, and what it uses.
type Rendered struct {
	Commit
	Kind string
	Uses []Use
}

// Times are when each of a repository's commits is made, the first at its creation; some lie after
// the anchor, and land as the simulated clock reaches them. An empty repository has none.
func (r *Repo) Times() []time.Time {
	if r.Empty {
		return nil
	}
	switch r.Kind {
	case KindPublisher:
		out := make([]time.Time, len(r.publisher.Releases))
		for i, rel := range r.publisher.Releases {
			out[i] = rel.At
		}
		return out
	case KindShared:
		rng := r.w.rng("times", r.FullName())
		out := []time.Time{r.Created}
		for range 3 + rng.IntN(4) {
			out = append(out, out[len(out)-1].Add(time.Duration(1+rng.IntN(60*24))*time.Hour))
		}
		return out
	}
	rng := r.w.rng("times", r.FullName())
	// How busy a repository is follows a long tail: most change rarely, a few constantly.
	activity := 1 / math.Pow(1-rng.Float64()*0.999, 0.6)
	n := max(1, int(float64(geometric(rng, r.w.Profile.CommitsPerRepo, 1))*activity/2))
	span := r.w.Profile.Anchor.Sub(r.Created)
	out := make([]time.Time, 0, n+4)
	out = append(out, r.Created)
	for range n - 1 {
		out = append(out, r.Created.Add(time.Duration(rng.Float64()*float64(span))).Truncate(time.Second))
	}
	slices.SortFunc(out, func(a, b time.Time) int { return a.Compare(b) })
	// After the anchor: pushes at the repository's own rate, for a year of simulated time.
	if rate := r.w.Profile.PushesPerRepoDay * activity / 2; rate > 0 && !r.Archived {
		at := r.w.Profile.Anchor
		for {
			at = at.Add(time.Duration(-math.Log(1-rng.Float64()) / rate * 24 * float64(time.Hour))).Truncate(time.Second)
			if at.After(r.w.Profile.Anchor.AddDate(1, 0, 0)) {
				break
			}
			out = append(out, at)
		}
	}
	// Two commits are never made in the same second: an order by time is the order made.
	for i := 1; i < len(out); i++ {
		if !out[i].After(out[i-1]) {
			out[i] = out[i-1].Add(time.Second)
		}
	}
	return out
}

// Head is the index of the last commit made by at, or -1 where none was.
func Head(times []time.Time, at time.Time) int {
	made, _ := slices.BinarySearchFunc(times, at, func(t, target time.Time) int {
		if t.After(target) {
			return 1
		}
		return -1
	})
	return made - 1
}

// History renders every commit a repository holds, after the anchor too. A publisher's needs the ids
// of the publishers it uses, which this computes.
func (r *Repo) History() ([]Rendered, error) {
	times := r.Times()
	switch r.Kind {
	case KindPublisher:
		return r.w.publisherHistory(r.publisher, times)
	case KindShared:
		return r.w.sharedHistory(r, times)
	}
	return r.w.consumerHistory(r, times)
}

// --- consumers ---

type recipe struct {
	path     string
	template int
	extra    []int
	salt     int
	refs     map[string]string
	shared   string
	locals   []string
}

type consumerState struct {
	workflows []*recipe
	actions   map[string]int
	lock      bool
	source    int
	edges     map[string]bool
	// rendered is each workflow and action the last commit held, by everything rendering it reads,
	// so a commit renders only what it changed.
	rendered map[string]renderedFile
}

type renderedFile struct {
	body []byte
	uses []string
}

func (w *World) consumerHistory(r *Repo, times []time.Time) ([]Rendered, error) {
	var out []Rendered
	err := w.replayConsumer(r, times, len(times)-1, func(i int, kind, message string, s *consumerState) error {
		files, uses, err := w.renderConsumer(r, s)
		if err != nil {
			return fmt.Errorf("%s at commit %d: %w", r.FullName(), i, err)
		}
		out = append(out, Rendered{Commit: Commit{At: times[i], Message: message, Files: files}, Kind: kind, Uses: uses})
		return nil
	})
	return out, err
}

// replayConsumer makes a consumer's changes through commit upto, handing each commit's state to each.
func (w *World) replayConsumer(r *Repo, times []time.Time, upto int,
	each func(i int, kind, message string, s *consumerState) error) error {
	if len(times) == 0 {
		return nil
	}
	rng := w.rng("content", r.FullName())
	s := &consumerState{actions: map[string]int{}, lock: rng.Float64() < w.Profile.LockAdoption, edges: map[string]bool{}}
	for _, kind := range []string{EdgeDynamicUses, EdgeInvalidYAML, EdgeHugeWorkflow, EdgeLinkOut} {
		s.edges[kind] = rng.Float64() < w.Profile.EdgeCases[kind]
	}
	for range geometric(rng, w.Profile.WorkflowsPerRepo, 1) {
		w.addWorkflow(r, s, rng)
	}
	if rng.Float64() < w.Profile.LocalActionShare {
		w.addLocalAction(s, rng)
	}
	for i := range min(upto+1, len(times)) {
		kind, message := "initial", "Initial commit\n"
		if i > 0 {
			kind, message = w.change(r, s, rng)
		}
		if err := each(i, kind, message, s); err != nil {
			return err
		}
	}
	return nil
}

// Layout is what a commit's tree holds where a listing looks: its workflow files, whether it keeps
// actions of its own, and whether it is an action itself.
type Layout struct {
	Workflows  []string
	ActionsDir bool
	RootAction bool
}

// LayoutAt is a repository's layout at commit head, made without rendering a file.
func (r *Repo) LayoutAt(head int) Layout {
	var l Layout
	switch r.Kind {
	case KindPublisher:
		for _, sub := range r.publisher.Paths {
			switch {
			case sub == "":
				l.RootAction = true
			case strings.HasPrefix(sub, ".github/workflows/"):
				l.Workflows = append(l.Workflows, path.Base(sub))
			case strings.HasPrefix(sub, ".github/actions/"):
				l.ActionsDir = true
			}
		}
	case KindShared:
		if r.Name == "ci-workflows" {
			for j := range r.w.Pool.Reusable {
				l.Workflows = append(l.Workflows, sharedWorkflowName(j))
			}
		}
	default:
		times := r.Times()
		_ = r.w.replayConsumer(r, times, head, func(i int, _, _ string, s *consumerState) error {
			if i != head {
				return nil
			}
			for _, rec := range s.workflows {
				l.Workflows = append(l.Workflows, path.Base(rec.path))
			}
			if s.lock {
				l.Workflows = append(l.Workflows, "actions.lock")
			}
			for kind, file := range edgeCaseFiles {
				if s.edges[kind] {
					l.Workflows = append(l.Workflows, file)
				}
			}
			l.ActionsDir = len(s.actions) > 0
			return nil
		})
	}
	slices.Sort(l.Workflows)
	return l
}

func (w *World) addWorkflow(r *Repo, s *consumerState, rng *rand.Rand) {
	t := rng.IntN(len(w.Pool.Workflows))
	name := strings.TrimSuffix(path.Base(w.Pool.Workflows[t].Origin), path.Ext(w.Pool.Workflows[t].Origin))
	p := fmt.Sprintf(".github/workflows/%s.yml", name)
	for n := 2; slices.ContainsFunc(s.workflows, func(x *recipe) bool { return x.path == p }); n++ {
		p = fmt.Sprintf(".github/workflows/%s-%d.yml", name, n)
	}
	rec := &recipe{path: p, template: t, salt: rng.IntN(1 << 20), refs: map[string]string{}}
	for range geometric(rng, w.Profile.ExtraJobsPerWorkflow, 0) {
		rec.extra = append(rec.extra, rng.IntN(len(w.Pool.Workflows)))
	}
	if w.Profile.SharedRepos && len(w.Pool.Reusable) > 0 && rng.Float64() < w.Profile.ReusableShare {
		rec.shared = fmt.Sprintf("%s/ci-workflows/.github/workflows/%s@main", r.Owner,
			sharedWorkflowName(rng.IntN(len(w.Pool.Reusable))))
	}
	for _, target := range w.templateTargets(rec) {
		rec.refs[target] = w.chooseRef(target, rng)
	}
	s.workflows = append(s.workflows, rec)
	slices.SortFunc(s.workflows, func(a, b *recipe) int { return strings.Compare(a.path, b.path) })
}

func (w *World) addLocalAction(s *consumerState, rng *rand.Rand) {
	if len(w.Pool.Composite) == 0 || len(s.workflows) == 0 {
		return
	}
	p := fmt.Sprintf(".github/actions/step-%d", len(s.actions)+1)
	s.actions[p] = rng.IntN(len(w.Pool.Composite))
	rec := s.workflows[rng.IntN(len(s.workflows))]
	rec.locals = append(rec.locals, "./"+p)
	for _, target := range w.targets(w.Pool.Composite[s.actions[p]]) {
		if _, ok := rec.refs[target]; !ok {
			rec.refs[target] = w.chooseRef(target, rng)
		}
	}
}

// change makes one commit's change to s, and says what it was.
func (w *World) change(r *Repo, s *consumerState, rng *rand.Rand) (string, string) {
	kind := weighted(rng, w.Profile.CommitKinds)
	switch kind {
	case KindWorkflowEdit:
		rec := s.workflows[rng.IntN(len(s.workflows))]
		rec.salt = rng.IntN(1 << 20)
		if rng.Float64() < 0.3 {
			rec.extra = append(rec.extra, rng.IntN(len(w.Pool.Workflows)))
			for _, target := range w.templateTargets(rec) {
				if _, ok := rec.refs[target]; !ok {
					rec.refs[target] = w.chooseRef(target, rng)
				}
			}
		}
		return kind, fmt.Sprintf("Edit %s\n", path.Base(rec.path))
	case KindRefBump, KindLockRefresh:
		if kind == KindLockRefresh && !s.lock {
			kind = KindRefBump
		}
		rec := s.workflows[rng.IntN(len(s.workflows))]
		targets := slices.Sorted(maps.Keys(rec.refs))
		if len(targets) == 0 {
			rec.salt = rng.IntN(1 << 20)
			return KindWorkflowEdit, fmt.Sprintf("Edit %s\n", path.Base(rec.path))
		}
		target := targets[rng.IntN(len(targets))]
		from := rec.refs[target]
		rec.refs[target] = w.chooseRef(target, rng)
		return kind, fmt.Sprintf("Bump %s from %s to %s\n", target, shortRef(from), shortRef(rec.refs[target]))
	case KindWorkflowAdd:
		w.addWorkflow(r, s, rng)
		return kind, "Add a workflow\n"
	case KindWorkflowRemove:
		if len(s.workflows) > 1 {
			i := rng.IntN(len(s.workflows))
			gone := s.workflows[i].path
			s.workflows = slices.Delete(s.workflows, i, i+1)
			return kind, fmt.Sprintf("Remove %s\n", path.Base(gone))
		}
	case KindActionAdd:
		w.addLocalAction(s, rng)
		return kind, "Add a composite action\n"
	}
	s.source++
	return KindSource, "Update the source\n"
}

func shortRef(ref string) string {
	if len(ref) == 40 {
		return ref[:7]
	}
	return ref
}

// templateTargets are the world targets a workflow recipe uses, as owner/repo[/path].
func (w *World) templateTargets(rec *recipe) []string {
	out := w.targets(w.Pool.Workflows[rec.template])
	for _, e := range rec.extra {
		out = append(out, w.targets(w.Pool.Workflows[e])...)
	}
	return out
}

// targets are the world targets a template uses, as owner/repo[/path].
func (w *World) targets(t *Template) []string {
	var out []string
	for _, u := range t.Uses {
		if target, ok := w.target(u); ok {
			out = append(out, target)
		}
	}
	return out
}

// target is the world's name for what a pool reference uses, without its ref.
func (w *World) target(u string) (string, bool) {
	repo, sub, _, ok := Reference(u)
	if !ok {
		return "", false
	}
	p, ok := w.byOriginal[strings.ToLower(repo)]
	if !ok {
		return "", false
	}
	if sub != "" {
		return p.FullName() + "/" + sub, true
	}
	return p.FullName(), true
}

// chooseRef names a version of target as a workflow would: a major tag, a release, a commit, a branch.
func (w *World) chooseRef(target string, rng *rand.Rand) string {
	p := w.publisherOf(target)
	if p == nil || len(p.Releases) == 0 {
		return "main"
	}
	// Most use a recent release; some are years behind.
	rel := p.Releases[len(p.Releases)-1-min(len(p.Releases)-1, geometric(rng, 1.5, 0))]
	switch weighted(rng, w.Profile.RefStyles) {
	case RefSemver:
		return rel.Tag()
	case RefSHA:
		return w.releaseCommit(p, rel)
	case RefBranch:
		return "main"
	}
	return fmt.Sprintf("v%d", rel.Major)
}

func (w *World) publisherOf(target string) *Publisher {
	parts := strings.SplitN(target, "/", 3)
	if len(parts) < 2 {
		return nil
	}
	r, ok := w.byName[strings.ToLower(parts[0]+"/"+parts[1])]
	if !ok {
		return nil
	}
	return r.publisher
}

// releaseCommit is the commit a release of p is tagged at.
func (w *World) releaseCommit(p *Publisher, rel Release) string {
	ids := w.publisherIDs(p)
	for i, r := range p.Releases {
		if r == rel && i < len(ids) {
			return ids[i]
		}
	}
	return ""
}

func (w *World) publisherIDs(p *Publisher) []string {
	w.mu.Lock()
	ids, ok := w.published[p.FullName()]
	w.mu.Unlock()
	if ok {
		return ids
	}
	history, err := w.publisherHistory(p, p.Times())
	if err != nil {
		return nil
	}
	_, ids = IDs(history)
	w.mu.Lock()
	w.published[p.FullName()] = ids
	w.mu.Unlock()
	return ids
}

// resolve is the commit a ref of target names: a release by tag or by commit, the latest of a major, or
// the publisher's last.
func (w *World) resolve(target, ref string) (*Publisher, string, Release, bool) {
	p := w.publisherOf(target)
	if p == nil || len(p.Releases) == 0 {
		return nil, "", Release{}, false
	}
	ids := w.publisherIDs(p)
	for i := len(p.Releases) - 1; i >= 0; i-- {
		rel := p.Releases[i]
		if ref == rel.Tag() || ref == ids[i] || ref == fmt.Sprintf("v%d", rel.Major) || ref == "main" {
			return p, ids[i], rel, true
		}
	}
	return p, "", Release{}, false
}

func (w *World) renderConsumer(r *Repo, s *consumerState) (map[string]File, []Use, error) {
	files := map[string]File{
		"README.md":   {ModeFile, []byte(fmt.Sprintf("# %s\n\nA synthetic repository of world %s.\n", r.Name, w.ID))},
		"src/main.go": {ModeFile, []byte(fmt.Sprintf("package main\n\n// revision %d\nfunc main() {}\n", s.source))},
	}
	var uses []Use
	held := make(map[string]renderedFile, len(s.workflows)+len(s.actions))
	render := func(key string, f func() ([]byte, []string, error)) (renderedFile, error) {
		got, ok := s.rendered[key]
		if !ok {
			body, u, err := f()
			if err != nil {
				return got, err
			}
			got = renderedFile{body, u}
		}
		held[key] = got
		return got, nil
	}
	for _, rec := range s.workflows {
		// Every field of the recipe, so one added later cannot render stale.
		got, err := render(fmt.Sprintf("workflow\x00%v", *rec), func() ([]byte, []string, error) { return w.renderWorkflow(rec) })
		if err != nil {
			return nil, nil, err
		}
		files[rec.path] = File{ModeFile, got.body}
		for _, target := range got.uses {
			uses = append(uses, Use{Path: rec.path, Target: target})
		}
	}
	for p, t := range s.actions {
		got, err := render("action\x00"+strconv.Itoa(t), func() ([]byte, []string, error) {
			return w.renderTemplate(w.Pool.Composite[t], nil, nil, nil)
		})
		if err != nil {
			return nil, nil, err
		}
		files[p+"/action.yml"] = File{ModeFile, got.body}
		for _, target := range got.uses {
			uses = append(uses, Use{Path: p + "/action.yml", Target: target})
		}
	}
	s.rendered = held
	if s.lock {
		files[".github/workflows/actions.lock"] = File{ModeFile, w.lockFile(uses)}
	}
	uses = append(uses, w.edgeCases(s, files)...)
	slices.SortFunc(uses, func(a, b Use) int { return strings.Compare(a.Path+"\x00"+a.Target, b.Path+"\x00"+b.Target) })
	return files, uses, nil
}

// renderWorkflow renders a recipe, rewriting every remote reference into the world.
func (w *World) renderWorkflow(rec *recipe) ([]byte, []string, error) {
	w.renders.Add(1)
	doc := clone(w.Pool.Workflows[rec.template].node)
	top := doc.Content[0]
	if name := mapValue(top, "name"); name != nil && name.Kind == yaml.ScalarNode {
		name.Value = fmt.Sprintf("%s (%d)", name.Value, rec.salt%997)
	}
	jobs := mapValue(top, "jobs")
	for i, e := range rec.extra {
		ej := mapValue(w.Pool.Workflows[e].node.Content[0], "jobs")
		if ej == nil || len(ej.Content) < 2 {
			continue
		}
		job := clone(ej.Content[1])
		dropKey(job, "needs")
		jobs.Content = append(jobs.Content, scalar(fmt.Sprintf("extra-%d", i+1)), job)
	}
	if len(rec.locals) > 0 {
		steps := firstSteps(jobs)
		for _, l := range rec.locals {
			if steps != nil {
				steps.Content = append(steps.Content, mapping("uses", l))
			}
		}
	}
	if rec.shared != "" {
		jobs.Content = append(jobs.Content, scalar("shared"), mapping("uses", rec.shared, "secrets", "inherit"))
	}
	var targets []string
	walkUses(doc, func(v *yaml.Node) {
		target, ok := w.target(v.Value)
		if !ok {
			if !strings.Contains(v.Value, "${{") {
				targets = append(targets, v.Value)
			}
			return
		}
		v.Style = 0
		if !strings.Contains(v.Value, "@") {
			v.Value = target
			targets = append(targets, v.Value)
			return
		}
		ref := rec.refs[target]
		if ref == "" {
			ref = "main"
		}
		v.Value = target + "@" + ref
		if len(ref) == 40 {
			if _, _, rel, ok := w.resolve(target, ref); ok {
				v.LineComment = rel.Tag()
			}
		}
		targets = append(targets, v.Value)
	})
	body, err := encode(doc)
	return body, targets, err
}

// renderTemplate renders an action or reusable workflow into the world. Inside a publisher every
// reference names the latest major of a publisher that cannot lead back to it, which needs no commit
// id; elsewhere a reference takes the ref rec chose for it, drawing one where rec has none, or the
// latest major where there is no rec.
func (w *World) renderTemplate(t *Template, within *Publisher, rec *recipe, rng *rand.Rand) ([]byte, []string, error) {
	w.renders.Add(1)
	doc := clone(t.node)
	var targets []string
	walkUses(doc, func(v *yaml.Node) {
		target, ok := w.target(v.Value)
		if !ok {
			if !strings.Contains(v.Value, "${{") {
				targets = append(targets, v.Value)
			}
			return
		}
		p := w.publisherOf(target)
		// A leaf uses nothing, and a publisher uses only those ranked after it otherwise, so no action
		// reaches itself.
		if within != nil && p != nil && (p == within || !p.leaf() && p.rank <= within.rank) {
			leaf := w.leafOtherThan(within)
			if leaf == nil {
				return
			}
			p, target = leaf, leaf.FullName()
		}
		if !strings.Contains(v.Value, "@") {
			v.Value = target
			targets = append(targets, v.Value)
			return
		}
		ref := "main"
		switch {
		case rec != nil && within == nil:
			if _, ok := rec.refs[target]; !ok {
				rec.refs[target] = w.chooseRef(target, rng)
			}
			ref = rec.refs[target]
		case p != nil && len(p.Releases) > 0:
			ref = fmt.Sprintf("v%d", p.Releases[len(p.Releases)-1].Major)
		}
		v.Value = target + "@" + ref
		v.Style = 0
		targets = append(targets, v.Value)
	})
	body, err := encode(doc)
	return body, targets, err
}

// leaf is a publisher whose actions use nothing.
func (p *Publisher) leaf() bool {
	if p.using == "composite" {
		return false
	}
	return !slices.ContainsFunc(p.Paths, func(sub string) bool { return strings.HasPrefix(sub, ".github/workflows/") })
}

func (w *World) leafOtherThan(p *Publisher) *Publisher {
	for _, leaf := range w.nodeLeaves {
		if leaf != p {
			return leaf
		}
	}
	return nil
}

// lockFile is .github/workflows/actions.lock for what the workflows use, as gh actions-lock writes it.
func (w *World) lockFile(uses []Use) []byte {
	byWorkflow := map[string][]string{}
	deps := map[string]bool{}
	for _, u := range uses {
		if !strings.HasPrefix(u.Path, ".github/workflows/") {
			continue
		}
		target, ref, ok := strings.Cut(u.Target, "@")
		if !ok || strings.Contains(target, "/.github/workflows/") {
			continue
		}
		if _, _, _, ok := w.resolve(target, ref); !ok {
			continue
		}
		// A lock resolves a repository at a ref, never a path beneath it.
		parts := strings.SplitN(target, "/", 3)
		key := parts[0] + "/" + parts[1] + "@" + ref
		byWorkflow[u.Path] = append(byWorkflow[u.Path], key)
		deps[key] = true
	}
	var b bytes.Buffer
	b.WriteString("# This file is machine-generated by `gh actions-lock`.\n# Do not edit by hand; run `gh actions-lock` to update.\n" +
		"# Docs: https://gh.io/actions-lockfile\nversion: 'v0.0.3'\nworkflows:\n")
	for _, p := range slices.Sorted(maps.Keys(byWorkflow)) {
		list := slices.Compact(slices.Sorted(slices.Values(byWorkflow[p])))
		fmt.Fprintf(&b, "    '%s':\n", p)
		for _, d := range list {
			fmt.Fprintf(&b, "        - '%s'\n", d)
		}
	}
	b.WriteString("dependencies:\n")
	for _, d := range slices.Sorted(maps.Keys(deps)) {
		target, ref, _ := strings.Cut(d, "@")
		p, commit, _, _ := w.resolve(target, ref)
		fmt.Fprintf(&b, "    '%s':\n        ref: '%s'\n        commit: 'sha1-%s'\n        owner_id: %d\n        repo_id: %d\n",
			d, ref, commit, p.OwnerID, p.ID)
	}
	return b.Bytes()
}

// dynamicUses is the reference the dynamic edge case writes, which no reader can resolve before it runs.
const dynamicUses = "${{ format('{0}/{1}@v1', github.repository_owner, matrix.step) }}"

// edgeCaseFiles are the workflow each rare shape is written as.
var edgeCaseFiles = map[string]string{EdgeDynamicUses: "dynamic.yml", EdgeInvalidYAML: "broken.yml",
	EdgeHugeWorkflow: "huge.yml", EdgeLinkOut: "outside.yml"}

// edgeCases adds the rare shapes a repository was drawn to hold, and the references they make.
func (w *World) edgeCases(s *consumerState, files map[string]File) []Use {
	var uses []Use
	at := func(kind string) string { return ".github/workflows/" + edgeCaseFiles[kind] }
	if s.edges[EdgeDynamicUses] {
		files[at(EdgeDynamicUses)] = File{ModeFile, []byte("name: dynamic\non: workflow_dispatch\njobs:\n" +
			"  run:\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        step: [one, two]\n" +
			"    steps:\n      - uses: " + dynamicUses + "\n")}
		uses = append(uses, Use{Path: at(EdgeDynamicUses), Target: dynamicUses})
	}
	if s.edges[EdgeInvalidYAML] {
		files[at(EdgeInvalidYAML)] = File{ModeFile, []byte("on: push\njobs:\n\tbuild:\n  runs-on: [unclosed\n")}
	}
	if s.edges[EdgeHugeWorkflow] {
		var b strings.Builder
		b.WriteString("name: huge\non: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n")
		for i := range 400 {
			fmt.Fprintf(&b, "      - name: step %d\n        run: echo %d\n", i, i)
		}
		files[at(EdgeHugeWorkflow)] = File{ModeFile, []byte(b.String())}
	}
	if s.edges[EdgeLinkOut] {
		files[at(EdgeLinkOut)] = File{ModeLink, []byte("../../../../../etc/passwd")}
	}
	return uses
}

// --- shared repositories ---

func sharedWorkflowName(i int) string { return "shared-" + strconv.Itoa(i+1) + ".yml" }

func (w *World) sharedHistory(r *Repo, times []time.Time) ([]Rendered, error) {
	rng := w.rng("content", r.FullName())
	out := make([]Rendered, 0, len(times))
	for i, at := range times {
		files := map[string]File{"README.md": {ModeFile, []byte(fmt.Sprintf("# %s\n\nrevision %d\n", r.Name, i))}}
		var uses []Use
		if r.Name == "ci-workflows" {
			for j, t := range w.Pool.Reusable {
				body, u, err := w.renderTemplate(t, nil, &recipe{refs: map[string]string{}}, rng)
				if err != nil {
					return nil, err
				}
				p := ".github/workflows/" + sharedWorkflowName(j)
				files[p] = File{ModeFile, body}
				for _, target := range u {
					uses = append(uses, Use{Path: p, Target: target})
				}
			}
		} else {
			for j, t := range w.Pool.Composite {
				body, u, err := w.renderTemplate(t, nil, nil, nil)
				if err != nil {
					return nil, err
				}
				p := fmt.Sprintf("actions/step-%d/action.yml", j+1)
				files[p] = File{ModeFile, body}
				for _, target := range u {
					uses = append(uses, Use{Path: p, Target: target})
				}
			}
		}
		out = append(out, Rendered{Commit: Commit{At: at, Message: fmt.Sprintf("Revise the shared CI (%d)\n", i),
			Files: files}, Kind: KindWorkflowEdit, Uses: uses})
	}
	return out, nil
}

// --- publishers ---

func (w *World) publisherHistory(p *Publisher, times []time.Time) ([]Rendered, error) {
	out := make([]Rendered, 0, len(times))
	for i, rel := range p.Releases {
		files := map[string]File{
			"README.md": {ModeFile, []byte(fmt.Sprintf("# %s\n\nStands in for %s in world %s.\n", p.Name, p.Original, w.ID))},
			"VERSION":   {ModeFile, []byte(rel.Tag() + "\n")},
		}
		var uses []Use
		for _, sub := range p.Paths {
			if strings.HasPrefix(sub, ".github/workflows/") {
				if len(w.Pool.Reusable) == 0 {
					continue
				}
				t := w.Pool.Reusable[int(fnvString(p.FullName()+sub))%len(w.Pool.Reusable)]
				body, u, err := w.renderTemplate(t, p, nil, nil)
				if err != nil {
					return nil, err
				}
				files[sub] = File{ModeFile, body}
				for _, target := range u {
					uses = append(uses, Use{Path: sub, Target: target})
				}
				continue
			}
			dir := sub
			if dir != "" {
				dir += "/"
			}
			body, u, err := w.publisherAction(p, sub, rel)
			if err != nil {
				return nil, err
			}
			files[dir+"action.yml"] = File{ModeFile, body}
			for _, target := range u {
				uses = append(uses, Use{Path: dir + "action.yml", Target: target})
			}
			switch p.using {
			case "node":
				files[dir+"dist/index.js"] = File{ModeFile, []byte(fmt.Sprintf("// %s %s\nconsole.log(%q)\n", p.Name, rel.Tag(), sub))}
			case "docker":
				files[dir+"Dockerfile"] = File{ModeFile, []byte("FROM alpine:3.20\nENTRYPOINT [\"true\"]\n")}
			}
		}
		out = append(out, Rendered{Commit: Commit{At: times[i], Message: "Release " + rel.Tag() + "\n", Files: files},
			Kind: "release", Uses: uses})
	}
	return out, nil
}

// publisherAction is the action.yml a publisher releases at sub: the pool's own where it holds one, a
// composite from the pool for a composite publisher, and a plain node or docker action otherwise.
func (w *World) publisherAction(p *Publisher, sub string, rel Release) ([]byte, []string, error) {
	if t, ok := w.Pool.rootActions[strings.ToLower(p.Original)]; ok && sub == "" {
		return w.renderTemplate(t, p, nil, nil)
	}
	if p.using == "composite" && len(w.Pool.Composite) > 0 {
		t := w.Pool.Composite[int(fnvString(p.FullName()+sub))%len(w.Pool.Composite)]
		return w.renderTemplate(t, p, nil, nil)
	}
	using := "node20\n  main: dist/index.js"
	if p.using == "docker" {
		using = "docker\n  image: Dockerfile"
	}
	return []byte(fmt.Sprintf("name: %s\ndescription: Stands in for %s %s.\ninputs:\n  token:\n    required: false\nruns:\n  using: %s\n",
		path.Join(p.Name, sub), p.Original, rel.Tag(), using)), nil, nil
}

// Tags are where a publisher's tags point, by the index of the commit each release is: each release,
// and each major at its latest. Any other repository tags nothing.
func (r *Repo) Tags() map[string]int {
	out := map[string]int{}
	if r.publisher == nil {
		return out
	}
	for i, rel := range r.publisher.Releases {
		out[rel.Tag()] = i
		out[fmt.Sprintf("v%d", rel.Major)] = i
	}
	return out
}

func fnvString(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// --- helpers for building nodes ---

func scalar(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v} }

func mapping(kv ...string) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for i := 0; i+1 < len(kv); i += 2 {
		n.Content = append(n.Content, scalar(kv[i]), scalar(kv[i+1]))
	}
	return n
}

func dropKey(n *yaml.Node, key string) {
	if n == nil || n.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			n.Content = append(n.Content[:i], n.Content[i+2:]...)
			return
		}
	}
}

// firstSteps is the steps of the first job that has them.
func firstSteps(jobs *yaml.Node) *yaml.Node {
	if jobs == nil {
		return nil
	}
	for i := 1; i < len(jobs.Content); i += 2 {
		if steps := mapValue(jobs.Content[i], "steps"); steps != nil && steps.Kind == yaml.SequenceNode {
			return steps
		}
	}
	return nil
}
