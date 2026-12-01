package synthetic

import (
	"path/filepath"
	"testing"
)

// The enterprise a scale run crawls: ten organizations of equal size, each read through its own
// installation and budget, whose pushes mostly change Actions code, since a push that changes only
// source is settled without an analysis and measures nothing a scale run is for.
func TestTheTenOrganizationEnterpriseIsWhatItsProfileSays(t *testing.T) {
	p, err := ReadProfile(filepath.Join("..", "..", "infra", "tests", "kind", "profiles", "ten-organizations.json"))
	if err != nil {
		t.Fatal(err)
	}
	w, err := New(1, 20_000, p, pool(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(w.Orgs()); got != 10 {
		t.Fatalf("the world holds %d organizations, want 10", got)
	}
	for _, org := range w.Orgs() {
		if n := len(w.Repositories(org)); n < 1_800 || n > 2_200 {
			t.Errorf("%s holds %d of 20,000 repositories, want about a tenth", org, n)
		}
	}

	kinds := map[string]int{}
	for _, r := range w.Repositories(w.Orgs()[0])[:300] {
		if r.Kind != KindConsumer || r.Empty {
			continue
		}
		history, err := r.History()
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range history {
			if c.At.After(p.Anchor) {
				kinds[c.Kind]++
			}
		}
	}
	pushes := 0
	for _, n := range kinds {
		pushes += n
	}
	if pushes < 200 || float64(kinds[KindSource]) > 0.25*float64(pushes) {
		t.Errorf("of %d pushes after the anchor, %d change only source; want most to change Actions code: %v",
			pushes, kinds[KindSource], kinds)
	}
}
