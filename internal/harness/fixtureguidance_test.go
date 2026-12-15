package harness

import (
	"strings"
	"testing"
)

func TestAuthoringAndDraftingAskForAnonymizedReproductions(t *testing.T) {
	for name, text := range map[string]string{
		"authoring": rules(Bounds{workspace: "/pack"}, nil, "acme/query"),
		"drafting":  (drafter{query: "acme/query"}).rules(),
	} {
		for _, required := range []string{"anonymized", "behavior", "private production"} {
			if !strings.Contains(text, required) {
				t.Errorf("%s guidance does not mention %q", name, required)
			}
		}
	}
}

// A condition is a string to the actions library, and a regular expression that stops at the first
// ")" read !(success() && github.actor == 'dependabot[bot]') as trusting the bot it excludes.
func TestAuthoringReadsAConditionByItsGroupsNotItsFirstParenthesis(t *testing.T) {
	text := rules(Bounds{workspace: "/pack"}, nil, "acme/query")
	for _, required := range []string{"balance parentheses", "quoted strings", "negated group"} {
		if !strings.Contains(text, required) {
			t.Errorf("authoring guidance does not mention %q", required)
		}
	}
}

// upload-artifact stopped uploading hidden files in v3.2.0 and v4.4.0, and a query that treated every
// release as one reported uploads that carry no credential.
func TestAuthoringAndDraftingTellAnActionsReleasesApart(t *testing.T) {
	for name, text := range map[string]string{
		"authoring": rules(Bounds{workspace: "/pack"}, nil, "acme/query"),
		"drafting":  (drafter{query: "acme/query"}).rules(),
	} {
		for _, required := range []string{"release", "default"} {
			if !strings.Contains(text, required) {
				t.Errorf("%s guidance does not mention %q", name, required)
			}
		}
	}
}
