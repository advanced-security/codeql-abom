package scenario

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// Export turns the recording at recording into the scenario at out. Every offset is taken from the
// first control; wherever the recording names the directories it was made in, a time it was made at
// or a tree it printed, a placeholder stands instead; and a recording that still names the machine
// it was made on, or holds a credential, is refused. The personas and the CodeQL are the scenario's
// own, as authored in out before recording began.
func Export(recording, out string) error {
	authored, _, err := Load(out)
	if err != nil {
		return fmt.Errorf("reading the authored scenario: %w", err)
	}
	var rec Recording
	if err := readJSON(filepath.Join(recording, recordingFile), &rec); err != nil {
		return err
	}
	var controls []Control
	if err := readLines(filepath.Join(recording, controlsLog), func(b []byte) error {
		var c Control
		err := json.Unmarshal(b, &c)
		controls = append(controls, c)
		return err
	}); err != nil {
		return err
	}
	if len(controls) == 0 {
		return errors.New("the recording holds no control")
	}
	var tools []ToolCall
	if err := readLines(filepath.Join(recording, toolsLog), func(b []byte) error {
		var t ToolCall
		err := json.Unmarshal(b, &t)
		tools = append(tools, t)
		return err
	}); err != nil {
		return err
	}
	x := &exporter{rec: rec, recording: recording, out: out, first: controls[0].At,
		home: homeDir(), user: os.Getenv("USER")}
	x.start = x.first.From(rec.Start)
	for _, dir := range []string{sessionsDir, runsDir, controlsDir} {
		if err := os.RemoveAll(filepath.Join(out, dir)); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(out, dir), 0o755); err != nil {
			return err
		}
	}
	s := Scenario{Format: Format, CodeQL: authored.CodeQL, Personas: authored.Personas}
	for i, c := range controls {
		if _, ok := authored.Persona(c.Persona); !ok {
			return fmt.Errorf("control %d was made as %q, who is not one of the scenario's personas", i+1, c.Persona)
		}
		c.At -= x.first
		if c.Body != nil {
			body, err := x.sanitize(string(c.Body))
			if err != nil {
				return fmt.Errorf("control %d: %w", i+1, err)
			}
			c.Body = json.RawMessage(body)
		}
		if c.Path, err = x.sanitize(c.Path); err != nil {
			return fmt.Errorf("control %d: %w", i+1, err)
		}
		if c.Session != "" {
			if c.Session, c.Pack, err = x.session(c.Session); err != nil {
				return fmt.Errorf("control %d: %w", i+1, err)
			}
		}
		if len(c.Landing) > 0 {
			if err := x.landing(filepath.Join(recording, controlLanding(i+1)),
				filepath.Join(out, controlLanding(i+1))); err != nil {
				return fmt.Errorf("control %d: %w", i+1, err)
			}
		}
		s.Controls = append(s.Controls, c)
	}
	kept, err := x.tools(tools, authored.CodeQL)
	if err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(out, toolsFile), kept); err != nil {
		return err
	}
	return writeJSON(filepath.Join(out, scenarioFile), s)
}

type exporter struct {
	rec       Recording
	recording string
	out       string
	first     Offset
	start     time.Time
	home      string
	user      string
	sessions  int
	trees     int
	analyses  int
	// treeDigests names each printed tree by its number, which a replay names by its own digest.
	treeDigests []treeName
}

func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

// session writes the recorded session named, under the next number, and answers that and the pack it
// left.
func (x *exporter) session(recorded string) (string, string, error) {
	var raw struct {
		Session
		Entries []json.RawMessage `json:"entries"`
		Control int               `json:"control"`
		Pack    string            `json:"pack"`
	}
	if err := readJSON(filepath.Join(x.recording, sessionsDir, recorded+".json"), &raw); err != nil {
		return "", "", fmt.Errorf("the session it began was never written down: %w", err)
	}
	x.sessions++
	name := fmt.Sprintf("%02d", x.sessions)
	s := raw.Session
	s.Start -= x.first
	entries := make([]json.RawMessage, 0, len(raw.Entries))
	for i, e := range raw.Entries {
		entry, err := x.entry(e)
		if err != nil {
			return "", "", fmt.Errorf("entry %d of session %s: %w", i+1, recorded, err)
		}
		entries = append(entries, entry)
	}
	body, err := json.MarshalIndent(struct {
		Session
		Entries []json.RawMessage `json:"entries"`
	}{s, entries}, "", "  ")
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(filepath.Join(x.out, sessionsDir, name+".json"), append(body, '\n'), 0o644); err != nil {
		return "", "", err
	}
	if err := x.landing(filepath.Join(x.recording, sessionsDir, recorded+".tar.gz"),
		filepath.Join(x.out, sessionsDir, name+".tar.gz")); err != nil {
		return "", "", err
	}
	return name, raw.Pack, nil
}

// entry is one kept entry as a scenario holds it: its tree's digest a placeholder wherever it is named,
// its offset from the scenario's start, and nothing of where or when it was recorded.
func (x *exporter) entry(raw json.RawMessage) (json.RawMessage, error) {
	var e Entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, err
	}
	text := string(raw)
	for _, t := range x.treeDigests {
		text = strings.ReplaceAll(text, t.digest, "{{abom:tree:"+t.n+"}}")
	}
	// A tree is named by number only after it is printed: its own entry keeps the digest it was printed
	// with, which a replay prints again and takes its own digest from.
	if e.Kind == store.EntryTree && e.Tree != nil {
		x.trees++
		x.treeDigests = append(x.treeDigests, treeName{store.TreeDigest(e.Tree.Body), strconv.Itoa(x.trees)})
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &fields); err != nil {
		return nil, err
	}
	at, err := json.Marshal(e.At - x.first)
	if err != nil {
		return nil, err
	}
	fields["at"] = at
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	clean, err := x.sanitize(string(body))
	return json.RawMessage(clean), err
}

type treeName struct{ digest, n string }

// tools keeps every answer given once the first control arrived, its offset from there, and the
// analyses it names copied beside the scenario.
func (x *exporter) tools(calls []ToolCall, codeql string) ([]ToolCall, error) {
	kept := []ToolCall{}
	for _, t := range calls {
		if t.Control == 0 || x.outside(t) {
			continue
		}
		if t.Tool == ToolVersion {
			var v string
			if err := json.Unmarshal(t.Answer, &v); err == nil && v != codeql {
				return nil, fmt.Errorf("the recording ran CodeQL %s, and the scenario names %s", v, codeql)
			}
		}
		t.At -= x.first
		var err error
		if t.Key, err = x.sanitize(t.Key); err != nil {
			return nil, err
		}
		if t.Answer != nil {
			answer, err := x.sanitize(string(t.Answer))
			if err != nil {
				return nil, fmt.Errorf("the %s answer for %s: %w", t.Tool, t.Key, err)
			}
			t.Answer = json.RawMessage(answer)
		}
		if t.File != "" {
			x.analyses++
			name := filepath.ToSlash(filepath.Join(runsDir, fmt.Sprintf("%03d.sarif", x.analyses)))
			body, err := os.ReadFile(filepath.Join(x.recording, filepath.FromSlash(t.File)))
			if err != nil {
				return nil, err
			}
			if body, err = normalizeSARIF(body); err != nil {
				return nil, fmt.Errorf("%s: %w", t.File, err)
			}
			clean, err := x.paths(string(body))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", t.File, err)
			}
			if err := os.WriteFile(filepath.Join(x.out, filepath.FromSlash(name)), []byte(clean), 0o644); err != nil {
				return nil, err
			}
			t.File = name
		}
		kept = append(kept, t)
	}
	return kept, nil
}

// landing copies what a session left in the pack, refusing a file that names the machine it was made
// on: those are what the agent wrote, and are kept as written or not at all.
func (x *exporter) landing(from, to string) error {
	bodies, err := readLanding(from)
	if err != nil {
		return err
	}
	for path, body := range bodies {
		if why := x.leaks(string(body)); why != "" {
			return fmt.Errorf("%s, which the session left in the pack, %s", path, why)
		}
	}
	f, err := os.Create(to)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	tw := tar.NewWriter(zw)
	names := make([]string, 0, len(bodies))
	for path := range bodies {
		names = append(names, path)
	}
	sort.Strings(names)
	for _, path := range names {
		body := bodies[path]
		if err := tw.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: int64(len(body)),
			ModTime: time.Unix(0, 0)}); err != nil {
			return errors.Join(err, f.Close())
		}
		if _, err := tw.Write(body); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	return errors.Join(tw.Close(), zw.Close(), f.Close())
}

// stamp is a time as ABOM writes one, in UTC or with an offset.
var stamp = regexp.MustCompile(`\b(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(\.\d{1,9})?(Z|[+-]\d{2}:\d{2})`)

// sanitize puts placeholders where text names the recording's directories or a time it was made at,
// and refuses what still names the machine.
func (x *exporter) sanitize(text string) (string, error) {
	text, err := x.paths(text)
	if err != nil {
		return "", err
	}
	end := x.start.Add(24 * time.Hour)
	text = stamp.ReplaceAllStringFunc(text, func(m string) string {
		t, err := time.Parse(time.RFC3339Nano, m)
		if err != nil || t.Before(x.rec.Start.Add(-time.Hour)) || t.After(end) {
			return m
		}
		layout := "n"
		if !strings.Contains(m, ".") {
			layout = "s"
		}
		return fmt.Sprintf("{{abom:at:%d:%s}}", t.Sub(x.start).Nanoseconds(), layout)
	})
	return text, nil
}

// paths puts placeholders where text names the recording's directories, the pack's before the
// workspace's that holds it, and refuses what still names the machine.
func (x *exporter) paths(text string) (string, error) {
	text = x.rooted(text)
	if why := x.leaks(text); why != "" {
		return "", errors.New(why)
	}
	return text, nil
}

// rooted puts placeholders where text names the recording's directories, in either form a path to
// them takes.
func (x *exporter) rooted(text string) string {
	for _, root := range []struct{ dir, placeholder string }{{x.rec.Pack, PackRoot}, {x.rec.Demo, DemoRoot}} {
		forms := []string{root.dir}
		if real, err := filepath.EvalSymlinks(root.dir); err == nil && real != root.dir {
			forms = append(forms, real)
		}
		for _, form := range forms {
			if form != "" {
				text = strings.ReplaceAll(text, form, root.placeholder)
			}
		}
	}
	return text
}

// outside is whether an answer is about queries outside the instance, as the suites of the machine a
// recording was made on are: a replay resolves only the instance's own pack, so it never asks, and no
// replay elsewhere could read the files the answer names.
func (x *exporter) outside(t ToolCall) bool {
	inside := func(path string) bool {
		rooted := x.rooted(path)
		return strings.HasPrefix(rooted, PackRoot) || strings.HasPrefix(rooted, DemoRoot)
	}
	switch t.Tool {
	case ToolResolveMetadata:
		if at := strings.LastIndex(t.Key, "@"); at >= 0 {
			return !inside(t.Key[:at])
		}
	case ToolResolveQueries:
		var paths []string
		if json.Unmarshal(t.Answer, &paths) == nil {
			return slices.ContainsFunc(paths, func(p string) bool { return !inside(p) })
		}
	}
	return false
}

// token is a GitHub credential as GitHub writes one.
var token = regexp.MustCompile(`\b(gh[opsur]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`)

// leaks says what of the recording machine text still names, empty when nothing.
func (x *exporter) leaks(text string) string {
	switch {
	case x.home != "" && strings.Contains(text, x.home):
		return "names the home directory it was recorded in"
	case len(x.user) > 2 && strings.Contains(text, "/"+x.user+"/"):
		return "names the account it was recorded by"
	case token.MatchString(text):
		return "holds a GitHub credential"
	}
	return ""
}

func readJSON(path string, v any) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}

func writeJSON(path string, v any) error {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(body, '\n'), 0o644)
}

func readLines(path string, each func([]byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	lines.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for lines.Scan() {
		if len(strings.TrimSpace(lines.Text())) == 0 {
			continue
		}
		if err := each(lines.Bytes()); err != nil {
			return err
		}
	}
	return lines.Err()
}

// sarifPlaceholder stands for where the CLI resolved a pack, as scripts/normalize-sarif-fixture.py
// writes it.
const sarifPlaceholder = "file:///codeql/"

// normalizeSARIF drops what CodeQL writes of the machine and the moment it ran, as the corpus fixtures
// are normalized: each run's invocations, and the location of every pack the tool resolved. Only
// fields ingest never reads are touched.
func normalizeSARIF(body []byte) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	runs, _ := doc["runs"].([]any)
	for _, r := range runs {
		run, ok := r.(map[string]any)
		if !ok {
			continue
		}
		delete(run, "invocations")
		scrubURIs(run["tool"])
	}
	out, err := json.MarshalIndent(doc, "", " ")
	return append(out, '\n'), err
}

func scrubURIs(node any) {
	switch v := node.(type) {
	case map[string]any:
		for key, value := range v {
			if s, ok := value.(string); ok && key == "uri" && strings.HasPrefix(s, "file://") {
				v[key] = sarifPlaceholder
				for _, marker := range []string{"/packages/", "/ql/"} {
					if at := strings.Index(s, marker); at >= 0 {
						v[key] = sarifPlaceholder + s[at+1:]
						break
					}
				}
				continue
			}
			scrubURIs(value)
		}
	case []any:
		for _, item := range v {
			scrubURIs(item)
		}
	}
}
