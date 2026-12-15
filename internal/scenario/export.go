package scenario

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/regular"
	"github.com/advanced-security/codeql-abom/internal/sarifin"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// Export turns a recording into a scenario, with placeholders for paths, times and trees.
func Export(recording, out string) error {
	if _, err := os.Lstat(filepath.Join(recording, lostLog)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s lost something while it was recorded (%s names what), so a scenario built from it "+
			"would be missing it; record it again", recording, lostLog)
	}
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
	x := &exporter{rec: rec, recording: recording, first: controls[0].At,
		home: cmp.Or(rec.Home, homeDir()), user: cmp.Or(rec.User, os.Getenv("USER"))}
	x.start = x.first.From(rec.Start)
	// Written beside out and moved in only once every check has passed, so a refusal leaves the scenario whole.
	staging, err := os.MkdirTemp(filepath.Dir(out), "."+filepath.Base(out)+"-export-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	x.out = staging
	for _, dir := range []string{sessionsDir, runsDir, controlsDir} {
		if err := os.MkdirAll(filepath.Join(staging, dir), 0o755); err != nil {
			return err
		}
	}
	s := Scenario{Format: Format, CodeQL: authored.CodeQL, ActionsAll: cmp.Or(rec.ActionsAll, authored.Scaffolded()),
		Capabilities: rec.Capabilities, Personas: authored.Personas}
	for i, c := range controls {
		p, ok := authored.Persona(c.Persona)
		if !ok {
			return fmt.Errorf("control %d was made as %q, who is not one of the scenario's personas", i+1, c.Persona)
		}
		// A replay decides each control by the scenario's roles, so one decided by another role would replay otherwise.
		if j := slices.IndexFunc(rec.Personas, func(q Persona) bool { return q.Username == p.Username }); j < 0 ||
			rec.Personas[j].Role != p.Role {
			return fmt.Errorf("control %d was made as %q, whom the recording did not decide as the scenario's %s",
				i+1, c.Persona, p.Role)
		}
		if c, err = x.control(i+1, c); err != nil {
			return fmt.Errorf("control %d: %w", i+1, err)
		}
		s.Controls = append(s.Controls, c)
	}
	kept, err := x.tools(tools, authored.CodeQL)
	if err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(staging, toolsFile), kept); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(staging, scenarioFile), s); err != nil {
		return err
	}
	return replaceWith(staging, out)
}

// control is the seq-th recorded control with placeholders, and what it changed in the pack exported.
func (x *exporter) control(seq int, c Control) (Control, error) {
	c.At -= x.first
	for i := range c.Landing {
		if c.Landing[i].At != nil {
			*c.Landing[i].At -= x.first
		}
	}
	var err error
	if c.Body != nil {
		body, err := x.sanitize(string(c.Body))
		if err != nil {
			return c, err
		}
		c.Body = json.RawMessage(body)
	}
	if c.Path, err = x.sanitize(c.Path); err != nil {
		return c, err
	}
	if c.Session != "" {
		if c.Session, c.Pack, err = x.session(c.Session); err != nil {
			return c, err
		}
	}
	if len(c.Landing) > 0 {
		from, to := filepath.Join(x.recording, recordedLanding(seq)), filepath.Join(x.out, controlLanding(seq))
		if err = x.landing(from, to); err != nil {
			return c, err
		}
	}
	// Provisioning locked the pack before the first control; a replay locks it there too.
	if seq == 1 && len(x.rec.Locks) > 0 {
		c.Locks = x.rec.Locks
		err = x.landing(filepath.Join(x.recording, locksArchive), filepath.Join(x.out, controlLocks(seq)))
	}
	return c, err
}

// replaceWith moves an export's directories and files from staging into out, over what was there.
func replaceWith(staging, out string) error {
	backup, err := os.MkdirTemp(filepath.Dir(out), "."+filepath.Base(out)+"-backup-")
	if err != nil {
		return err
	}
	var saved, installed []string
	rollback := func(cause error) error {
		var restore error
		for _, name := range installed {
			restore = errors.Join(restore, os.RemoveAll(filepath.Join(out, name)))
		}
		for _, name := range saved {
			restore = errors.Join(restore, os.Rename(filepath.Join(backup, name), filepath.Join(out, name)))
		}
		if restore != nil {
			return errors.Join(cause, fmt.Errorf("restoring scenario from %s: %w", backup, restore))
		}
		return errors.Join(cause, os.RemoveAll(backup))
	}
	for _, name := range []string{sessionsDir, runsDir, controlsDir, toolsFile, scenarioFile} {
		if err := os.Rename(filepath.Join(out, name), filepath.Join(backup, name)); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return rollback(err)
			}
		} else {
			saved = append(saved, name)
		}
		if err := os.Rename(filepath.Join(staging, name), filepath.Join(out, name)); err != nil {
			return rollback(err)
		}
		installed = append(installed, name)
	}
	return os.RemoveAll(backup)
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

// session writes a recorded session under the next number.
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
	for i := range s.Landing {
		if s.Landing[i].At != nil {
			*s.Landing[i].At -= x.first
		}
	}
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
		filepath.Join(x.out, sessionLanding(name))); err != nil {
		return "", "", err
	}
	return name, raw.Pack, nil
}

// entry is a kept entry with placeholders and its offset from the scenario's start.
func (x *exporter) entry(raw json.RawMessage) (json.RawMessage, error) {
	var e Entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, err
	}
	text := string(raw)
	for _, t := range x.treeDigests {
		text = strings.ReplaceAll(text, t.digest, "{{abom:tree:"+t.n+"}}")
	}
	// A tree's own entry keeps its digest; only later entries name it by number.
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

// tools keeps every answer after the first control, with the analyses it names.
func (x *exporter) tools(calls []ToolCall, codeql string) ([]ToolCall, error) {
	kept := []ToolCall{}
	for _, t := range calls {
		if t.Control == 0 || x.outside(t) {
			continue
		}
		if t.Tool == ToolVersion || t.Tool == ToolTesterVersion || t.Tool == ToolPrinterVersion {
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
		if t.Err, err = x.sanitize(t.Err); err != nil {
			return nil, fmt.Errorf("the %s error for %s: %w", t.Tool, t.Key, err)
		}
		if t.ErrData != nil {
			data, err := x.sanitize(string(t.ErrData))
			if err != nil {
				return nil, fmt.Errorf("the %s error details for %s: %w", t.Tool, t.Key, err)
			}
			t.ErrData = json.RawMessage(data)
		}
		if t.Answer != nil {
			answer, err := x.sanitize(string(t.Answer))
			if err != nil {
				return nil, fmt.Errorf("the %s answer for %s: %w", t.Tool, t.Key, err)
			}
			t.Answer = json.RawMessage(answer)
		}
		if t.File != "" {
			if t.File, err = x.analysis(t.File); err != nil {
				return nil, err
			}
		}
		kept = append(kept, t)
	}
	return kept, nil
}

// analysis writes what a recorded analysis found under the next number, as findings a run can read.
func (x *exporter) analysis(file string) (string, error) {
	x.analyses++
	name := filepath.ToSlash(filepath.Join(runsDir, fmt.Sprintf("%03d.sarif", x.analyses)))
	body, err := os.ReadFile(filepath.Join(x.recording, filepath.FromSlash(file)))
	if err != nil {
		return "", err
	}
	if body, err = normalizeSARIF(body); err != nil {
		return "", fmt.Errorf("%s: %w", file, err)
	}
	if err := sarifin.Stream(bytes.NewReader(body), sarifin.Handler{}); err != nil {
		return "", fmt.Errorf("%s holds findings no run can read: %w", file, err)
	}
	clean, err := x.paths(string(body))
	if err != nil {
		return "", fmt.Errorf("%s: %w", file, err)
	}
	return name, os.WriteFile(filepath.Join(x.out, filepath.FromSlash(name)), []byte(clean), 0o644)
}

// landing copies a session's pack changes with the pack's placeholder, refusing files that name the machine.
func (x *exporter) landing(from, to string) error {
	bodies, err := readLanding(from)
	if err != nil {
		return err
	}
	pack := dirForms(x.rec.Pack)
	for path, body := range bodies {
		bodies[path] = []byte(placehold(string(body), pack, PackRoot))
		if why := x.leaks(string(bodies[path])); why != "" {
			return fmt.Errorf("%s, which the session left in the pack, %s", path, why)
		}
	}
	if len(bodies) == 0 {
		return nil
	}
	// As plain files, by their paths in the pack, so a reviewer reads them and git stores each once.
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(to)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for path, body := range bodies {
		if !regular.Plain(path) {
			return outside(path)
		}
		file := filepath.FromSlash(path)
		if err := root.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := root.WriteFile(file, body, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// stamp is a time as ABOM writes one, in UTC or with an offset.
var stamp = regexp.MustCompile(`\b(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(\.\d{1,9})?(Z|[+-]\d{2}:\d{2})`)

// sanitize replaces directories and times with placeholders, refusing machine names.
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

// paths replaces the recording's directories with placeholders, refusing machine names.
func (x *exporter) paths(text string) (string, error) {
	text = x.rooted(text)
	if why := x.leaks(text); why != "" {
		return "", errors.New(why)
	}
	return text, nil
}

// rooted replaces the recording's directories in either path form.
func (x *exporter) rooted(text string) string {
	return placehold(placehold(text, dirForms(x.rec.Pack), PackRoot), dirForms(x.rec.Demo), DemoRoot)
}

// outside reports whether an answer is about queries outside the instance's pack.
func (x *exporter) outside(t ToolCall) bool {
	inside := func(path string) bool {
		rooted := x.rooted(path)
		return strings.HasPrefix(rooted, PackRoot) || strings.HasPrefix(rooted, DemoRoot)
	}
	switch t.Tool {
	case ToolResolveMetadata:
		var k metadataKey
		if json.Unmarshal([]byte(t.Key), &k) == nil {
			return !inside(k.Path)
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
	case len(x.user) > 2 && slices.ContainsFunc([]string{"/home/", "/Users/", `\Users\`}, func(dir string) bool {
		sep := dir[len(dir)-1:]
		return strings.Contains(text, dir+x.user+sep)
	}):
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

// sarifPlaceholder matches scripts/normalize-sarif-fixture.py.
const sarifPlaceholder = "file:///codeql/"

// normalizeSARIF drops machine- and time-specific fields that ingest ignores.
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
