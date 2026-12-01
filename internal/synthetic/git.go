package synthetic

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Commit is one commit of a synthetic history: its whole tree, and when and why it was made.
type Commit struct {
	At      time.Time
	Message string
	Files   map[string]File
}

// IDs are the names git gives a history's commits, in order: each commit's tree and the commit itself.
func IDs(history []Rendered) (trees, commits []string) {
	parent := ""
	for _, c := range history {
		tree := BuildTree(c.Files).SHA
		parent = CommitID(tree, parent, c.At, c.Message)
		trees, commits = append(trees, tree), append(commits, parent)
	}
	return trees, commits
}

// Materialize writes history into a new bare repository at dir with git fast-import, which a git
// smart HTTP service then serves, and leaves no ref: where each points depends on when it is read, so
// setting them is the caller's. It answers the commit ids git gave, which IDs already knew.
func Materialize(ctx context.Context, dir string, history []Rendered) ([]string, error) {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	run := func(stdin []byte, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = GitEnvironment()
		cmd.Stdin = bytes.NewReader(stdin)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
	if _, err := run(nil, "init", "--quiet", "--bare", "--initial-branch", "main", dir); err != nil {
		return nil, err
	}
	marks := filepath.Join(dir, "abom-marks")
	if _, err := run(importStream(history), "--git-dir", dir, "fast-import", "--quiet", "--export-marks="+marks); err != nil {
		return nil, err
	}
	body, err := os.ReadFile(marks)
	if err != nil {
		return nil, err
	}
	_ = os.Remove(marks)
	if len(history) > 0 {
		if _, err := run(nil, "--git-dir", dir, "update-ref", "-d", "refs/heads/main"); err != nil {
			return nil, err
		}
	}
	ids := make([]string, len(history))
	for line := range strings.Lines(string(body)) {
		line = strings.TrimSpace(line)
		mark, sha, ok := strings.Cut(line, " ")
		n, err := strconv.Atoi(strings.TrimPrefix(mark, ":"))
		if !ok || err != nil || n < 1 || n > len(history) {
			return nil, fmt.Errorf("git fast-import marked %q", line)
		}
		ids[n-1] = sha
	}
	config, err := os.OpenFile(filepath.Join(dir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	// Served read-only: partial clones and fetches by commit, as GitHub serves them, and never a push.
	_, err = config.WriteString("[uploadpack]\n\tallowFilter = true\n\tallowAnySHA1InWant = true\n" +
		"[http]\n\treceivepack = false\n")
	if err := errors.Join(err, config.Close()); err != nil {
		return nil, err
	}
	return ids, nil
}

// importStream is history as git fast-import reads it, each commit holding its whole tree.
func importStream(history []Rendered) []byte {
	var b bytes.Buffer
	data := func(body []byte) {
		fmt.Fprintf(&b, "data %d\n", len(body))
		b.Write(body)
		b.WriteByte('\n')
	}
	for i, c := range history {
		stamp := fmt.Sprintf("%s <%s> %d +0000", authorName, authorEmail, c.At.Unix())
		fmt.Fprintf(&b, "commit refs/heads/main\nmark :%d\nauthor %s\ncommitter %s\n", i+1, stamp, stamp)
		data([]byte(c.Message))
		if i > 0 {
			fmt.Fprintf(&b, "from :%d\n", i)
		}
		b.WriteString("deleteall\n")
		paths := make([]string, 0, len(c.Files))
		for p := range c.Files {
			paths = append(paths, p)
		}
		slices.Sort(paths)
		for _, p := range paths {
			fmt.Fprintf(&b, "M %s inline %s\n", c.Files[p].Mode, p)
			data(c.Files[p].Body)
		}
	}
	b.WriteString("done\n")
	return b.Bytes()
}

// SetRefs points a materialized repository's refs where they are now, by commit id, writing each
// whole before it is seen: a fetch reading them as they change sees the old answer or the new one.
func SetRefs(dir string, refs map[string]string) error {
	for name, sha := range refs {
		if !strings.HasPrefix(name, "refs/") || strings.Contains(name, "..") {
			return fmt.Errorf("%q is not a ref", name)
		}
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		tmp := path + ".lock"
		if err := os.WriteFile(tmp, []byte(sha+"\n"), 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmp, path); err != nil {
			return err
		}
	}
	return nil
}

// Refs reads the refs a materialized repository holds as loose files, by name.
func Refs(dir string) (map[string]string, error) {
	out := map[string]string{}
	root := filepath.Join(dir, "refs")
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(p, ".lock") {
			return err
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = strings.TrimSpace(string(body))
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if packed, perr := os.Open(filepath.Join(dir, "packed-refs")); perr == nil {
		defer packed.Close()
		s := bufio.NewScanner(packed)
		for s.Scan() {
			sha, name, ok := strings.Cut(s.Text(), " ")
			if ok && !strings.HasPrefix(sha, "#") && !strings.HasPrefix(sha, "^") {
				if _, loose := out[name]; !loose {
					out[name] = sha
				}
			}
		}
	}
	return out, err
}

// GitEnvironment is named, not inherited: no operator configuration, hook or key takes part.
func GitEnvironment() []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.TempDir(),
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	}
}
