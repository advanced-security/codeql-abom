package synthetic

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // git names objects by SHA-1; this computes the names git would.
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
)

// File modes as a tree records them.
const (
	ModeFile       = "100644"
	ModeExecutable = "100755"
	ModeLink       = "120000"
	modeTree       = "40000"
)

// File is one path of a commit's tree.
type File struct {
	Mode string
	Body []byte
}

// objectID is the name git gives an object of kind holding body.
func objectID(kind string, body []byte) string {
	h := sha1.New() //nolint:gosec // see the import
	fmt.Fprintf(h, "%s %d\x00", kind, len(body))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// BlobID is the name git gives a file's content.
func BlobID(body []byte) string { return objectID("blob", body) }

// TreeEntry is one entry of a recursive tree listing.
type TreeEntry struct {
	Path string
	Mode string
	Type string // blob or tree
	SHA  string
}

// Tree is what a commit's tree holds, listed as git ls-tree -r -t would: every path, directories
// included, and the tree's own id.
type Tree struct {
	SHA     string
	Entries []TreeEntry
}

type treeNode struct {
	files map[string]File
	dirs  map[string]*treeNode
}

// BuildTree names the tree holding files, by path, as git would.
func BuildTree(files map[string]File) Tree {
	root := &treeNode{files: map[string]File{}, dirs: map[string]*treeNode{}}
	for p, f := range files {
		parts := strings.Split(p, "/")
		n := root
		for _, d := range parts[:len(parts)-1] {
			next, ok := n.dirs[d]
			if !ok {
				next = &treeNode{files: map[string]File{}, dirs: map[string]*treeNode{}}
				n.dirs[d] = next
			}
			n = next
		}
		n.files[parts[len(parts)-1]] = f
	}
	var entries []TreeEntry
	sha := writeTree(root, "", &entries)
	slices.SortFunc(entries, func(a, b TreeEntry) int { return strings.Compare(a.Path, b.Path) })
	return Tree{SHA: sha, Entries: entries}
}

func writeTree(n *treeNode, prefix string, entries *[]TreeEntry) string {
	type item struct{ name, mode, kind, sha string }
	items := make([]item, 0, len(n.files)+len(n.dirs))
	for name, f := range n.files {
		items = append(items, item{name, f.Mode, "blob", BlobID(f.Body)})
	}
	for name, d := range n.dirs {
		items = append(items, item{name, modeTree, "tree", writeTree(d, prefix+name+"/", entries)})
	}
	// Git orders a directory as though its name ended in a slash.
	key := func(i item) string {
		if i.kind == "tree" {
			return i.name + "/"
		}
		return i.name
	}
	slices.SortFunc(items, func(a, b item) int { return strings.Compare(key(a), key(b)) })
	var body bytes.Buffer
	for _, i := range items {
		raw, _ := hex.DecodeString(i.sha)
		fmt.Fprintf(&body, "%s %s\x00", i.mode, i.name)
		body.Write(raw)
		mode := i.mode
		if i.kind == "tree" {
			mode = "040000"
		}
		*entries = append(*entries, TreeEntry{Path: prefix + i.name, Mode: mode, Type: i.kind, SHA: i.sha})
	}
	return objectID("tree", body.Bytes())
}

// Every synthetic commit is by nobody, at an address that cannot receive mail.
const (
	authorName  = "ABOM Simulation"
	authorEmail = "sim@abom.invalid"
)

// CommitID names the commit of tree after parent, empty for a first commit, made at at with message,
// as git fast-import writes it.
func CommitID(tree, parent string, at time.Time, message string) string {
	return objectID("commit", commitBody(tree, parent, at, message))
}

func commitBody(tree, parent string, at time.Time, message string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "tree %s\n", tree)
	if parent != "" {
		fmt.Fprintf(&b, "parent %s\n", parent)
	}
	stamp := fmt.Sprintf("%s <%s> %d +0000", authorName, authorEmail, at.Unix())
	fmt.Fprintf(&b, "author %s\ncommitter %s\n\n%s", stamp, stamp, message)
	return b.Bytes()
}
