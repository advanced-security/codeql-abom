package scenario

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// Append adds what the recording at recording kept to the history the scenario at out already holds,
// as later steps, gap after its last: a re-test under CodeQL codeql once the pin moved, recorded over
// a Demo built from the scenario. The steps already there keep the CodeQL they ran under, and the
// scenario names codeql, which its history now ends under.
func Append(recording, out, codeql string, gap time.Duration) error {
	was, wasTools, err := Load(out)
	if err != nil {
		return err
	}
	span, err := Span(out, was, wasTools)
	if err != nil {
		return err
	}
	scratch, err := os.MkdirTemp("", "abom-scenario-")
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
		if len(c.Landing) > 0 {
			if err := os.MkdirAll(filepath.Join(out, controlsDir), 0o755); err != nil {
				return err
			}
			if err := os.Rename(filepath.Join(scratch, controlLanding(i+1)),
				filepath.Join(out, controlLanding(n.controls+i+1))); err != nil {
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

// numbering places what a recording appends after what a scenario holds: its offsets after the
// scenario's last, and its sessions, runs and trees numbered after the scenario's.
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
		body, err := os.ReadFile(filepath.Join(dir, sessionsDir, c.Session+".json"))
		if err != nil {
			return n, err
		}
		for _, m := range treePlaceholder.FindAllStringSubmatch(string(body), -1) {
			tree, _ := strconv.Atoi(m[1])
			n.trees = max(n.trees, tree)
		}
	}
	runs, err := filepath.Glob(filepath.Join(dir, runsDir, "*.sarif"))
	n.runs = len(runs)
	return n, err
}

// tool places an appended answer after the scenario's, moving the analysis it names from scratch into
// out under the next number.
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
	if err := os.Rename(filepath.Join(scratch, filepath.FromSlash(t.File)),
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

// session moves the appended session named from scratch into out under the next number, its entries
// at their places after the scenario's history, answering the name it now has.
func (n *numbering) session(scratch, out, name string) (string, error) {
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
	return renamed, os.Rename(filepath.Join(scratch, sessionsDir, name+".tar.gz"),
		filepath.Join(out, sessionsDir, renamed+".tar.gz"))
}
