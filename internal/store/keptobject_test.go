package store

import (
	"slices"
	"testing"
	"time"
)

// An analysis's SARIF and the attestation that signed it are kept in the object store for long-tail
// analysis, and the run they came from says where each is and what it holds: a document nobody can
// find again is not kept.
func TestARunSaysWhereItsKeptDocumentsAreAndWhatTheyHold(t *testing.T) {
	s := newTestStore(t)
	run, err := s.RecordQueryRun(QueryRun{QueryID: "abom/findings", Repository: "octo/app", DBCommit: "deadbeef",
		AnalysisMode: AnalysisModeRegular})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	first := []KeptObject{
		{Name: "findings.sarif", Key: "sarif/discovery/a1/findings.sarif", SHA256: "s1", Bytes: 253_000},
		{Name: "attestation.json", Key: "sarif/discovery/a1/attestation.json", SHA256: "t1", Bytes: 12_000},
	}
	if err := s.RecordKeptObjects(run, first, at); err != nil {
		t.Fatal(err)
	}
	// The same work analyzed again keeps its newer documents in place of the older.
	again := []KeptObject{{Name: "findings.sarif", Key: "sarif/discovery/a2/findings.sarif", SHA256: "s2", Bytes: 254_000}}
	if err := s.RecordKeptObjects(run, again, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	got, err := s.KeptObjects(run)
	if err != nil {
		t.Fatal(err)
	}
	want := []KeptObject{first[1], again[0]}
	if !slices.Equal(got, want) {
		t.Errorf("the run's kept documents are %+v, want %+v", got, want)
	}
}
