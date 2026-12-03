package synthetic

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Template is one workflow or action file a world composes repositories from, as read.
type Template struct {
	// Origin is where it was read: owner/repo/path in its pool root.
	Origin string
	Body   []byte
	node   *yaml.Node
	// Uses are the remote references it makes, as written.
	Uses []string
	// Using is how an action runs: composite, node or docker; empty for a workflow.
	Using string
}

// Pool is every template a world composes from. The same pool and seed always make the same world.
type Pool struct {
	Workflows []*Template
	// Reusable are the workflows another calls, on workflow_call.
	Reusable []*Template
	// Composite are the composite actions a publisher or a repository's own actions are drawn from.
	Composite []*Template
	// Remote are the repositories the templates use, as owner/repo, most used first; Subpaths are the
	// actions and workflows each is used at beneath its root.
	Remote   []string
	Subpaths map[string][]string
	// Digest names the pool's contents.
	Digest string
	// rootActions are the action.yml at the root of a repository the pool holds, by owner/repo.
	rootActions map[string]*Template
}

// LoadPool reads every workflow and action beneath roots, each laid out owner/repo/path.
func LoadPool(roots ...string) (*Pool, error) {
	p := &Pool{Subpaths: map[string][]string{}, rootActions: map[string]*Template{}}
	seen := map[string]bool{}
	digest := sha256.New()
	for _, root := range roots {
		files, err := yamlFiles(root)
		if err != nil {
			return nil, fmt.Errorf("reading the template pool at %s: %w", root, err)
		}
		for _, path := range files {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return nil, err
			}
			rel = filepath.ToSlash(rel)
			parts := strings.SplitN(rel, "/", 3)
			if len(parts) < 3 {
				continue
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			sum := sha256.Sum256(body)
			key := hex.EncodeToString(sum[:])
			if seen[key] {
				continue
			}
			t, kind := classify(rel, parts[2], body)
			if t == nil {
				continue
			}
			seen[key] = true
			digest.Write([]byte(rel))
			digest.Write(sum[:])
			switch kind {
			case "workflow":
				p.Workflows = append(p.Workflows, t)
			case "reusable":
				p.Reusable = append(p.Reusable, t)
			case "composite":
				p.Composite = append(p.Composite, t)
			}
			if kind != "workflow" && kind != "reusable" && (parts[2] == "action.yml" || parts[2] == "action.yaml") {
				p.rootActions[strings.ToLower(parts[0]+"/"+parts[1])] = t
			}
		}
	}
	if len(p.Workflows) == 0 {
		return nil, errors.New("the template pool holds no workflow to compose a repository from")
	}
	p.Digest = hex.EncodeToString(digest.Sum(nil))[:16]
	p.index()
	return p, nil
}

func yamlFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// A recorded Demo history is not an owner's repositories: its query test fixtures are no template.
		if d.IsDir() && path != root {
			if _, err := os.Stat(filepath.Join(path, "scenario.json")); err == nil {
				return filepath.SkipDir
			}
		}
		if name := d.Name(); d.Type().IsRegular() && (strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			files = append(files, path)
		}
		return nil
	})
	slices.Sort(files)
	return files, err
}

// classify reads one file as a template of a kind, or as none.
func classify(origin, inRepo string, body []byte) (*Template, string) {
	var doc yaml.Node
	if yaml.Unmarshal(body, &doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode ||
		hasMergeKey(&doc) {
		return nil, ""
	}
	top := doc.Content[0]
	t := &Template{Origin: origin, Body: body, node: &doc}
	t.Uses = remoteUses(&doc)
	switch {
	case strings.HasPrefix(inRepo, ".github/workflows/"):
		jobs := mapValue(top, "jobs")
		if jobs == nil || jobs.Kind != yaml.MappingNode || len(jobs.Content) == 0 || mapValue(top, "on") == nil {
			return nil, ""
		}
		if triggers(mapValue(top, "on"))["workflow_call"] {
			return t, "reusable"
		}
		return t, "workflow"
	case filepath.Base(inRepo) == "action.yml" || filepath.Base(inRepo) == "action.yaml":
		runs := mapValue(top, "runs")
		using := mapValue(runs, "using")
		if using == nil || using.Kind != yaml.ScalarNode {
			return nil, ""
		}
		switch u := strings.ToLower(using.Value); {
		case u == "composite":
			t.Using = "composite"
		case strings.HasPrefix(u, "node"):
			t.Using = "node"
		case u == "docker":
			t.Using = "docker"
		default:
			return nil, ""
		}
		return t, t.Using
	}
	return nil, ""
}

// index ranks the repositories the templates use by how many templates use them.
func (p *Pool) index() {
	count := map[string]int{}
	subpaths := map[string]map[string]bool{}
	for _, group := range [][]*Template{p.Workflows, p.Reusable, p.Composite} {
		for _, t := range group {
			for _, u := range t.Uses {
				repo, sub, _, ok := Reference(u)
				if !ok {
					continue
				}
				count[repo]++
				if subpaths[repo] == nil {
					subpaths[repo] = map[string]bool{}
				}
				subpaths[repo][sub] = true
			}
		}
	}
	for repo := range count {
		p.Remote = append(p.Remote, repo)
	}
	slices.SortFunc(p.Remote, func(a, b string) int {
		if count[a] != count[b] {
			return count[b] - count[a]
		}
		return strings.Compare(a, b)
	})
	for repo, subs := range subpaths {
		for s := range subs {
			p.Subpaths[repo] = append(p.Subpaths[repo], s)
		}
		slices.Sort(p.Subpaths[repo])
	}
}

// The names GitHub gives an account and a repository. A reference naming neither is kept as written:
// it names nothing a world could publish.
var (
	accountName    = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$`)
	repositoryName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// Reference reads a remote `uses:`, owner/repo[/path][@ref], as the repository it names, lower-cased
// as GitHub matches it, the path within it and the ref, or false for anything else: a local or docker
// reference, an expression, or a name GitHub could not give.
func Reference(u string) (repo, sub, ref string, ok bool) {
	target, ref, _ := strings.Cut(strings.TrimSpace(u), "@")
	if strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") || strings.HasPrefix(target, "docker://") ||
		strings.Contains(u, "${{") || strings.ContainsAny(target, " \t:") {
		return "", "", "", false
	}
	parts := strings.SplitN(target, "/", 3)
	if len(parts) < 2 || !accountName.MatchString(parts[0]) || !repositoryName.MatchString(parts[1]) ||
		parts[1] == "." || parts[1] == ".." {
		return "", "", "", false
	}
	if len(parts) == 3 {
		sub = strings.Trim(parts[2], "/")
	}
	return strings.ToLower(parts[0] + "/" + parts[1]), sub, ref, true
}

// remoteUses are the remote references a document makes, in the order written.
func remoteUses(n *yaml.Node) []string {
	var out []string
	walkUses(n, func(v *yaml.Node) {
		if _, _, _, ok := Reference(v.Value); ok {
			out = append(out, v.Value)
		}
	})
	return out
}

// usesWritten are the uses a reader of body finds, in the order written, expanding each alias where it
// is written as GitHub does: an anchored step written again as an alias is a second use. An expression
// names nothing before it runs, and a body no reader parses makes none.
func usesWritten(body []byte) []string {
	var doc yaml.Node
	if yaml.Unmarshal(body, &doc) != nil {
		return nil
	}
	var out []string
	expandUses(&doc, func(v string) {
		if !strings.Contains(v, "${{") {
			out = append(out, v)
		}
	})
	return out
}

// expandUses calls visit with the value of every uses key, reading an alias as what it names.
func expandUses(n *yaml.Node, visit func(string)) {
	switch {
	case n == nil:
	case n.Kind == yaml.AliasNode:
		expandUses(n.Alias, visit)
	case n.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			v := n.Content[i+1]
			if v.Kind == yaml.AliasNode {
				v = v.Alias
			}
			if n.Content[i].Value == "uses" && v.Kind == yaml.ScalarNode {
				visit(v.Value)
				continue
			}
			expandUses(v, visit)
		}
	default:
		for _, c := range n.Content {
			expandUses(c, visit)
		}
	}
}

// hasMergeKey reports a `<<` merge key anywhere in n, which GitHub refuses.
func hasMergeKey(n *yaml.Node) bool {
	if n == nil {
		return false
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].ShortTag() == "!!merge" {
				return true
			}
		}
	}
	return slices.ContainsFunc(n.Content, hasMergeKey)
}

// walkUses calls visit with every scalar written as a uses key's value. It follows no alias, so each
// reference is visited once, where it is written; usesWritten counts the uses an alias adds.
func walkUses(n *yaml.Node, visit func(*yaml.Node)) {
	if n == nil {
		return
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if k, v := n.Content[i], n.Content[i+1]; k.Value == "uses" && v.Kind == yaml.ScalarNode {
				visit(v)
				continue
			}
			walkUses(n.Content[i+1], visit)
		}
		return
	}
	for _, c := range n.Content {
		walkUses(c, visit)
	}
}

func mapValue(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// triggers are the events an on: names, in any of its three spellings.
func triggers(on *yaml.Node) map[string]bool {
	out := map[string]bool{}
	switch on.Kind {
	case yaml.ScalarNode:
		out[on.Value] = true
	case yaml.SequenceNode:
		for _, c := range on.Content {
			out[c.Value] = true
		}
	case yaml.MappingNode:
		for i := 0; i < len(on.Content); i += 2 {
			out[on.Content[i].Value] = true
		}
	}
	return out
}

// clone is a deep copy of a node, so rendering one repository never edits the pool.
func clone(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	c := *n
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, child := range n.Content {
		c.Content[i] = clone(child)
	}
	if n.Alias != nil {
		c.Alias = clone(n.Alias)
	}
	return &c
}

// encode writes a document as YAML.
func encode(doc *yaml.Node) ([]byte, error) {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
