// Package scenario records a Demo's history and replays it into other instances.
package scenario

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/advanced-security/codeql-abom/internal/access"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/customql"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// Format is the layout this package reads and writes; a scenario in another is refused, not guessed at.
const Format = 1

// The files a scenario directory holds.
const (
	scenarioFile = "scenario.json"
	toolsFile    = "tools.json"
	sessionsDir  = "sessions"
	runsDir      = "runs"
	controlsDir  = "controls"
)

// PersonaHeader names the persona for a control; only an in-process replay acts on it.
const PersonaHeader = "X-Abom-Demo-Persona"

// Placeholders stand for the recording's directories.
const (
	PackRoot = "{{abom:pack}}"
	DemoRoot = "{{abom:demo}}"
)

// Scenario is a recorded history an instance is built from.
type Scenario struct {
	Format int `json:"format"`
	// CodeQL is the release every recorded answer came from.
	CodeQL string `json:"codeql"`
	// ActionsAll is the codeql/actions-all the query pack was scaffolded with when the history began.
	ActionsAll   string        `json:"actionsAll,omitempty"`
	Capabilities *Capabilities `json:"capabilities,omitempty"`
	Personas     []Persona     `json:"personas"`
	// Controls are what the server was asked to do, in the order it was asked.
	Controls []Control `json:"controls"`
}

type Capabilities struct {
	Tester       bool `json:"tester"`
	Printer      bool `json:"printer"`
	Files        bool `json:"files"`
	RunInstaller bool `json:"runInstaller"`
	Authoring    bool `json:"authoring"`
}

// Persona is a fictional person who signed in to the instance the scenario was recorded on.
type Persona struct {
	Username string `json:"username"`
	Name     string `json:"name"`
	Role     string `json:"role"`
}

// Issuer is the fictional provider the personas signed in through.
const Issuer = "https://sign-in.demo.invalid"

// User is the persona as sign-in vouched for them.
func (p Persona) User() access.User {
	group := "demo-" + p.Role + "s"
	return access.User{ID: Issuer + "#" + p.Username, Name: p.Name, Username: p.Username, Role: p.Role,
		Claimed: []string{group}, Grants: []access.Grant{{By: group, Role: p.Role}},
		Provider: strings.TrimPrefix(Issuer, "https://")}
}

// Principal is the persona as a decision names them.
func (p Persona) Principal() authz.Principal { return p.User().Principal() }

// Control is one request the server was asked to act on.
type Control struct {
	// At is when it arrived, after the scenario's first control.
	At      Offset          `json:"at"`
	Persona string          `json:"persona"`
	Method  string          `json:"method"`
	Path    string          `json:"path"`
	Body    json.RawMessage `json:"body,omitempty"`
	// Status is how the server answered, which a replay must answer too.
	Status int `json:"status"`
	// Session names the session this control began, which ran to its end before the next control.
	Session string `json:"session,omitempty"`
	// Stopped is whether this control stopped the session the control before it began, while it worked.
	Stopped bool `json:"stopped,omitempty"`
	// Pack is the digest of the query pack once the control, and any session it began, was done.
	Pack string `json:"pack"`
	// CodeQL is the release in use when the control arrived, where it differs from the scenario's.
	CodeQL string `json:"codeql,omitempty"`
	// Landing lists pack files the control changed outside a session; contents are under controls/NNN.
	Landing []Landed `json:"landing,omitempty"`
	// Locks are the lock files provisioning gave the pack before the control arrived, which a history never
	// writes; contents are under controls/NNN-locks.
	Locks []Landed `json:"locks,omitempty"`
	// Capabilities are what the server an appended recording was made on offered, from this control on.
	Capabilities *Capabilities `json:"capabilities,omitempty"`
}

// controlLanding names the directory holding what the control numbered seq left in the pack.
func controlLanding(seq int) string {
	return filepath.Join(controlsDir, fmt.Sprintf("%03d", seq))
}

// controlLocks names the directory holding the locks the pack was given before the control numbered seq.
func controlLocks(seq int) string { return controlLanding(seq) + "-locks" }

// lockFile is what `codeql pack install` names the lock it writes beside a pack's qlpack.yml.
const lockFile = "codeql-pack.lock.yml"

// isLock reports whether a pack path names a lock file.
func isLock(path string) bool { return path == lockFile || strings.HasSuffix(path, "/"+lockFile) }

// recordedLanding names a recording's archive of what the control numbered seq left in the pack.
func recordedLanding(seq int) string { return controlLanding(seq) + ".tar.gz" }

// sessionLanding names the directory holding what the session named name left in the pack.
func sessionLanding(name string) string { return filepath.Join(sessionsDir, name) }

// Offset is how long after the scenario's first control something happened, in milliseconds.
type Offset int64

// OffsetOf is t's offset from start.
func OffsetOf(start, t time.Time) Offset { return Offset(t.Sub(start).Milliseconds()) }

// From is the time the offset names after start.
func (o Offset) From(start time.Time) time.Time {
	return start.Add(time.Duration(o) * time.Millisecond)
}

// Session is everything one agent session kept, and what it left in the pack.
type Session struct {
	Request   int64  `json:"request,omitempty"`
	Run       int64  `json:"run,omitempty"`
	QueryID   string `json:"queryId,omitempty"`
	StartedBy string `json:"startedBy"`
	Model     string `json:"model"`
	Start     Offset `json:"start"`
	// Entries are what it kept, in the order it kept them; its end is one of them.
	Entries []Entry `json:"entries"`
	// Landing lists pack files the session changed; contents are in the directory of its name beside it.
	Landing []Landed `json:"landing"`
}

// Entry is one thing a session kept, and when.
type Entry struct {
	At Offset `json:"at"`
	store.AuthoringEntry
}

// Landed is a changed file's digest before and after; empty means created or removed.
type Landed struct {
	Path   string  `json:"path"`
	Before string  `json:"before,omitempty"`
	After  string  `json:"after,omitempty"`
	At     *Offset `json:"at,omitempty"`
}

// ToolCall is one answer CodeQL gave the server outside a session, looked up again by what was asked.
type ToolCall struct {
	// Control is the control under way, or the last done, when it was asked.
	Control int    `json:"control"`
	At      Offset `json:"at"`
	Tool    string `json:"tool"`
	Key     string `json:"key"`
	// Answer is what came back, and Err why nothing did.
	Answer  json.RawMessage `json:"answer,omitempty"`
	Err     string          `json:"err,omitempty"`
	ErrKind string          `json:"errKind,omitempty"`
	ErrData json.RawMessage `json:"errData,omitempty"`
	// File names what an analysis wrote, beside the scenario.
	File string `json:"file,omitempty"`
	// Canceled is whether the cancel of the run it answered cut the call short.
	Canceled bool `json:"canceled,omitempty"`
	// cancels marks a run's last answer before the recording canceled it, where a replay cancels it too.
	cancels bool
}

// The tools whose answers a scenario keeps.
const (
	ToolVersion         = "version"
	ToolTesterVersion   = "tester-version"
	ToolPrinterVersion  = "printer-version"
	ToolResolveQueries  = "resolve-queries"
	ToolResolveMetadata = "resolve-metadata"
	ToolAnalyze         = "analyze"
	ToolRunTests        = "run-tests"
	ToolPrintAST        = "print-ast"
	ToolInstallPack     = "install-pack"
	ToolRunInstall      = "run-install"
)

// TestsKey is what a test run is looked up by: the tests it was asked to run.
func TestsKey(tests []string) string { return strings.Join(tests, ",") }

// Load reads the scenario at dir.
func Load(dir string) (Scenario, []ToolCall, error) {
	var s Scenario
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Scenario{}, nil, err
	}
	defer func() { _ = root.Close() }()
	body, err := readScenarioFile(root, scenarioFile)
	if err != nil {
		return Scenario{}, nil, err
	}
	if err := json.Unmarshal(body, &s); err != nil {
		return Scenario{}, nil, fmt.Errorf("reading %s: %w", scenarioFile, err)
	}
	if s.Format != Format {
		return Scenario{}, nil, fmt.Errorf("%s is format %d, and this build reads format %d", scenarioFile,
			s.Format, Format)
	}
	if err := s.check(); err != nil {
		return Scenario{}, nil, err
	}
	var tools []ToolCall
	body, err = readScenarioFile(root, toolsFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return Scenario{}, nil, err
	default:
		if err := json.Unmarshal(body, &tools); err != nil {
			return Scenario{}, nil, fmt.Errorf("reading %s: %w", toolsFile, err)
		}
	}
	return s, tools, nil
}

// check refuses a scenario whose controls name a persona it does not have, or come out of order.
func (s Scenario) check() error {
	if s.CodeQL == "" {
		return errors.New("a scenario names the CodeQL its answers came from")
	}
	if len(s.Controls) > 0 && s.ActionsAll == "" {
		return errors.New("a scenario with a history names the codeql/actions-all its pack began with")
	}
	named := map[string]bool{}
	if err := checkPersonas(s.Personas); err != nil {
		return err
	}
	for _, p := range s.Personas {
		named[p.Username] = true
	}
	for i, c := range s.Controls {
		if !named[c.Persona] {
			return fmt.Errorf("control %d is made as %q, who is not one of the scenario's personas", i+1, c.Persona)
		}
		if i > 0 && c.At < s.Controls[i-1].At {
			return fmt.Errorf("control %d arrives before the one ahead of it", i+1)
		}
	}
	return nil
}

// checkPersonas refuses a persona without a username or one of ABOM's roles.
func checkPersonas(roster []Persona) error {
	for _, p := range roster {
		if p.Username == "" || authz.Rank(p.Role) == 0 {
			return fmt.Errorf("persona %q needs a username and one of ABOM's roles, not %q", p.Username, p.Role)
		}
	}
	return nil
}

// Persona is the one named, and whether there is one.
func (s Scenario) Persona(username string) (Persona, bool) {
	i := slices.IndexFunc(s.Personas, func(p Persona) bool { return p.Username == username })
	if i < 0 {
		return Persona{}, false
	}
	return s.Personas[i], true
}

// Began is the CodeQL release the history began under.
func (s Scenario) Began() string {
	if len(s.Controls) == 0 {
		return s.CodeQL
	}
	return cmp.Or(s.Controls[0].CodeQL, s.CodeQL)
}

// Scaffolded is the codeql/actions-all the history's query pack began with; one not yet
// recorded is begun now, under the scaffold's own.
func (s Scenario) Scaffolded() string {
	return cmp.Or(s.ActionsAll, customql.ActionsAll)
}

// outside refuses a name a scenario holds that would reach out of the scenario's directory.
func outside(name string) error {
	return fmt.Errorf("%q names a path outside the scenario", name)
}

// LoadSession reads the session a control names.
func LoadSession(dir, name string) (Session, error) {
	var s Session
	body, err := readSessionFile(dir, name)
	if err != nil {
		return Session{}, err
	}
	if err := json.Unmarshal(body, &s); err != nil {
		return Session{}, fmt.Errorf("reading session %s: %w", name, err)
	}
	return s, nil
}

func readSessionFile(dir, name string) ([]byte, error) {
	if !filepath.IsLocal(name) {
		return nil, outside(name)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return readScenarioFile(root, filepath.ToSlash(filepath.Join(sessionsDir, name+".json")))
}

// Span is how long the scenario lasted: from its first control to the last thing anything did.
func Span(dir string, s Scenario, tools []ToolCall) (Offset, error) {
	var last Offset
	for _, c := range s.Controls {
		last = max(last, c.At)
		if c.Session == "" {
			continue
		}
		session, err := LoadSession(dir, c.Session)
		if err != nil {
			return 0, err
		}
		for _, e := range session.Entries {
			last = max(last, e.At)
		}
	}
	for _, t := range tools {
		last = max(last, t.At)
	}
	return last, nil
}

// Clock is the time a replay stands at, which it moves as the record says time passed.
type Clock struct{ at atomic.Int64 }

// NewClock is a clock standing at t.
func NewClock(t time.Time) *Clock {
	c := &Clock{}
	c.Set(t)
	return c
}

// Now is the time the clock stands at.
func (c *Clock) Now() time.Time { return time.Unix(0, c.at.Load()).UTC() }

// Set moves the clock forward to t, never back.
func (c *Clock) Set(t time.Time) {
	for {
		at := c.at.Load()
		if t.UnixNano() <= at {
			return
		}
		if c.at.CompareAndSwap(at, t.UnixNano()) {
			return
		}
	}
}

// PackDigest hashes the pack at root, ignoring CodeQL's caches.
func PackDigest(root string) (string, error) { return packDigest(root, nil) }

func packDigest(root string, seen map[string]fileStamp) (string, error) {
	files, err := packFiles(root, seen)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, f := range sortedKeys(files) {
		fmt.Fprintf(h, "%s\x00%s\x00", f, files[f])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// PackFiles digests every file of the pack at root that a scenario carries, by slash path within it.
func PackFiles(root string) (map[string]string, error) { return packFiles(root, nil) }

// fileStamp is what says a file is as it was when it was digested.
type fileStamp struct {
	size, modified int64
	digest         string
}

// packFiles is PackFiles, re-reading only files changed since seen; nil reads all. A file naming the pack's
// directory, as a test database does, is digested with its placeholder there, as a scenario holds it.
func packFiles(root string, seen map[string]fileStamp) (map[string]string, error) {
	out := map[string]string{}
	forms := dirForms(root)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && path == root {
				return filepath.SkipDir
			}
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && rebuilt(rel, true) {
				return filepath.SkipDir
			}
			return nil
		}
		if rebuilt(rel, false) || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		stamp := fileStamp{size: info.Size(), modified: info.ModTime().UnixNano()}
		if was, ok := seen[rel]; ok && was.size == stamp.size && was.modified == stamp.modified {
			out[rel] = was.digest
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = digestOf([]byte(placehold(string(body), forms, PackRoot)))
		if seen != nil {
			stamp.digest = out[rel]
			seen[rel] = stamp
		}
		return nil
	})
	return out, err
}

func digestOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// rebuilt reports whether a pack path is rebuilt on each machine rather than carried: CodeQL's cache, and
// a test database's contents, which the CLI extracts again from its fixtures. Of a test database only
// codeql-database.yml is carried, which says it was extracted and when. Locks are carried, since an
// evaluation's identity digests them.
func rebuilt(rel string, dir bool) bool {
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		if strings.HasSuffix(part, ".testproj") {
			return dir || parts[len(parts)-1] != "codeql-database.yml"
		}
	}
	return dir && parts[len(parts)-1] == ".codeql"
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Rooted replaces each placeholder in s with the directory it stands for.
func Rooted(s, pack, demo string) string {
	return strings.NewReplacer(PackRoot, pack, DemoRoot, demo).Replace(s)
}

// dirForms is dir as named and as its links resolve, the names a tool might write it by.
func dirForms(dir string) []string {
	if dir == "" {
		return nil
	}
	forms := []string{dir}
	if real, err := filepath.EvalSymlinks(dir); err == nil && real != dir {
		forms = append(forms, real)
	}
	return forms
}

// placehold replaces every one of forms in text with placeholder, longest first, since one name of a
// directory can lie inside another.
func placehold(text string, forms []string, placeholder string) string {
	forms = slices.Clone(forms)
	slices.SortFunc(forms, func(a, b string) int { return len(b) - len(a) })
	for _, form := range forms {
		if form != "" {
			text = strings.ReplaceAll(text, form, placeholder)
		}
	}
	return text
}
