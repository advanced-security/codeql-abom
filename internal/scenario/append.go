package scenario

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// Append adds a recording, such as a re-test, to the scenario at out, gap after its last step.
func Append(recording, out, codeql string, gap time.Duration) error {
	was, wasTools, err := Load(out)
	if err != nil {
		return err
	}
	span, err := Span(out, was, wasTools)
	if err != nil {
		return err
	}
	// Beside out, so moving what it holds into out is a rename on one filesystem.
	scratch, err := os.MkdirTemp(filepath.Dir(out), "."+filepath.Base(out)+"-append-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	if err := writeJSON(filepath.Join(scratch, scenarioFile), Scenario{Format: Format, CodeQL: codeql,
		Personas: was.Personas}); err != nil {
		return err
	}
	if err := Export(recording, scratch); err != nil {
		return err
	}
	added, addedTools, err := Load(scratch)
	if err != nil {
		return err
	}
	n, err := numberedAfter(out, was, span+Offset(gap.Milliseconds()))
	if err != nil {
		return err
	}
	// A control names its CodeQL only where it is not the release the history ends under.
	for i := range was.Controls {
		if codeql != was.CodeQL {
			was.Controls[i].CodeQL = cmp.Or(was.Controls[i].CodeQL, was.CodeQL)
		}
	}
	for i, c := range added.Controls {
		c.At += n.shift
		c.Body = json.RawMessage(n.text(string(c.Body)))
		c.Path = n.text(c.Path)
		if c.Session != "" {
			if c.Session, err = n.session(scratch, out, c.Session); err != nil {
				return err
			}
		}
		if len(c.Landing) > 0 || len(c.Locks) > 0 {
			if err := n.files(scratch, out, i+1, c); err != nil {
				return err
			}
		}
		was.Controls = append(was.Controls, c)
	}
	for _, t := range addedTools {
		if t, err = n.tool(scratch, out, t); err != nil {
			return err
		}
		wasTools = append(wasTools, t)
	}
	was.CodeQL = codeql
	if err := writeJSON(filepath.Join(out, toolsFile), wasTools); err != nil {
		return err
	}
	return writeJSON(filepath.Join(out, scenarioFile), was)
}

// numbering places appended steps, sessions, runs and trees after the scenario's.
type numbering struct {
	shift                    Offset
	controls, sessions, runs int
	trees                    int
}

func numberedAfter(dir string, s Scenario, shift Offset) (numbering, error) {
	n := numbering{shift: shift, controls: len(s.Controls)}
	for _, c := range s.Controls {
		if c.Session == "" {
			continue
		}
		n.sessions++
		if !filepath.IsLocal(c.Session) {
			return n, outside(c.Session)
		}
		var s struct {
			Entries []struct {
				Kind string `json:"kind"`
			} `json:"entries"`
		}
		if err := readJSON(filepath.Join(dir, sessionsDir, c.Session+".json"), &s); err != nil {
			return n, err
		}
		for _, e := range s.Entries {
			if e.Kind == store.EntryTree {
				n.trees++
			}
		}
	}
	runs, err := filepath.Glob(filepath.Join(dir, runsDir, "*.sarif"))
	n.runs = len(runs)
	return n, err
}

// files moves what the appended control numbered seq left, and was locked with, into out after the history's.
func (n *numbering) files(scratch, out string, seq int, c Control) error {
	if err := os.MkdirAll(filepath.Join(out, controlsDir), 0o755); err != nil {
		return err
	}
	if len(c.Landing) > 0 {
		if err := moveLanding(filepath.Join(scratch, controlLanding(seq)),
			filepath.Join(out, controlLanding(n.controls+seq))); err != nil {
			return err
		}
	}
	if len(c.Locks) == 0 {
		return nil
	}
	return moveLanding(filepath.Join(scratch, controlLocks(seq)), filepath.Join(out, controlLocks(n.controls+seq)))
}

// tool appends an answer, moving its analysis into out under the next number.
func (n *numbering) tool(scratch, out string, t ToolCall) (ToolCall, error) {
	t.Control += n.controls
	t.At += n.shift
	t.Key = n.text(t.Key)
	if t.Answer != nil {
		t.Answer = json.RawMessage(n.text(string(t.Answer)))
	}
	if t.File == "" {
		return t, nil
	}
	n.runs++
	name := filepath.ToSlash(filepath.Join(runsDir, fmt.Sprintf("%03d.sarif", n.runs)))
	from := filepath.FromSlash(t.File)
	if !filepath.IsLocal(from) {
		return t, outside(t.File)
	}
	if err := os.Rename(filepath.Join(scratch, from),
		filepath.Join(out, filepath.FromSlash(name))); err != nil {
		return t, err
	}
	t.File = name
	return t, nil
}

// text moves every time text names by the shift, and renumbers every tree it names.
func (n numbering) text(text string) string {
	text = atPlaceholder.ReplaceAllStringFunc(text, func(m string) string {
		parts := atPlaceholder.FindStringSubmatch(m)
		ns, _ := strconv.ParseInt(parts[1], 10, 64)
		return fmt.Sprintf("{{abom:at:%d:%s}}", ns+int64(time.Duration(n.shift)*time.Millisecond), parts[2])
	})
	return treePlaceholder.ReplaceAllStringFunc(text, func(m string) string {
		tree, _ := strconv.Atoi(treePlaceholder.FindStringSubmatch(m)[1])
		return fmt.Sprintf("{{abom:tree:%d}}", n.trees+tree)
	})
}

// session moves an appended session into out under the next number.
func (n *numbering) session(scratch, out, name string) (string, error) {
	if !filepath.IsLocal(name) {
		return "", outside(name)
	}
	n.sessions++
	renamed := fmt.Sprintf("%02d", n.sessions)
	body, err := os.ReadFile(filepath.Join(scratch, sessionsDir, name+".json"))
	if err != nil {
		return "", err
	}
	var s struct {
		Session
		Entries []json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal([]byte(n.text(string(body))), &s); err != nil {
		return "", err
	}
	s.Start += n.shift
	for i, raw := range s.Entries {
		var at struct {
			At Offset `json:"at"`
		}
		if err := json.Unmarshal(raw, &at); err != nil {
			return "", err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return "", err
		}
		fields["at"], _ = json.Marshal(at.At + n.shift)
		if s.Entries[i], err = json.Marshal(fields); err != nil {
			return "", err
		}
	}
	if err := writeJSON(filepath.Join(out, sessionsDir, renamed+".json"), s); err != nil {
		return "", err
	}
	return renamed, moveLanding(filepath.Join(scratch, sessionLanding(name)), filepath.Join(out, sessionLanding(renamed)))
}

// moveLanding moves a landing's directory, which a landing that only removed files does not have.
func moveLanding(from, to string) error {
	if _, err := os.Stat(from); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := os.RemoveAll(to); err != nil {
		return err
	}
	return os.Rename(from, to)
}
