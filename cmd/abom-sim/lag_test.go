package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/simgithub"
)

// lag carries the store's reading of each repository's analyzed commit, as psql prints it, to the
// simulator, and keeps what the simulator answers as one row a reading: a repository read with no
// analyzed commit is one ABOM has not analyzed, not one analyzed at an empty commit.
func TestLagCarriesTheStoresReadingToTheSimulatorAndKeepsARowAReading(t *testing.T) {
	var posted []map[string]string
	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Analyzed map[string]string `json:"analyzed"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/_sim/freshness" || json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		posted = append(posted, body.Analyzed)
		_ = json.NewEncoder(w).Encode(simgithub.Freshness{Changed: 3, Fresh: 1, Stale: 1, Unanalyzed: 1,
			StalenessP50: 60, StalenessP95: 120, StalenessMax: 180, CaughtUp: 4, CaughtUpLagSum: 360})
	}))
	defer sim.Close()
	dir := t.TempDir()
	reading := filepath.Join(dir, "analyzed.tsv")
	if err := os.WriteFile(reading, []byte("sim--enterprise/a\tAAA111\nsim--enterprise/b\t\n\nSim--Enterprise/C\tccc222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	csv := filepath.Join(dir, "freshness.csv")
	for range 2 {
		var stdout bytes.Buffer
		if err := run(context.Background(), []string{"lag", "--sim", sim.URL, "--analyzed", reading, "--out", csv},
			&stdout, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), "1 stale") {
			t.Errorf("lag printed %q", stdout.String())
		}
	}
	want := map[string]string{"sim--enterprise/a": "AAA111", "Sim--Enterprise/C": "ccc222"}
	if len(posted) != 2 || len(posted[0]) != len(want) || posted[0]["sim--enterprise/a"] != want["sim--enterprise/a"] ||
		posted[0]["Sim--Enterprise/C"] != want["Sim--Enterprise/C"] {
		t.Errorf("lag posted %v, want %v twice", posted, want)
	}
	rows, err := os.ReadFile(csv)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rows)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "time,") || !strings.HasSuffix(lines[1], ",3,1,1,1,60,120,180,4,90") {
		t.Errorf("the CSV kept is:\n%s\nwant a header and a row a reading ending ,3,1,1,1,60,120,180,4,90", rows)
	}

	if err := os.WriteFile(reading, []byte("sim--enterprise/a AAA111\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"lag", "--sim", sim.URL, "--analyzed", reading}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil ||
		!strings.Contains(err.Error(), "line 1") {
		t.Errorf("a reading that is not tab-separated was taken: %v", err)
	}
}
