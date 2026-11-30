package execution

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// cliFindings is SARIF the CodeQL CLI wrote running the findings suites.
const cliFindings = "../../testdata/closure/findings.sarif"

// analysisWithFindings is an analysis that also ran the findings suites.
func analysisWithFindings(ctx context.Context, t expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
	out, err := analysis(ctx, t, dir)
	if err != nil {
		return out, err
	}
	sarif, err := os.ReadFile(cliFindings)
	if err != nil {
		return out, err
	}
	out.SarifPath = filepath.Join(dir, "findings.sarif")
	return out, os.WriteFile(out.SarifPath, sarif, 0o644)
}

// objectsUnder lists every object the store holds under prefix.
func objectsUnder(t *testing.T, store DirStore, prefix string) []string {
	t.Helper()
	var keys []string
	root := filepath.Join(string(store), filepath.FromSlash(prefix))
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(string(store), p)
		keys = append(keys, filepath.ToSlash(rel))
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return keys
}

// sarifNamed has the worker name its SARIF named, under a result it signs again; findings.sarif is
// the name it is given anyway.
func sarifNamed(t *testing.T, f *fixture, named string) func(ObjectStore, string) {
	return func(objects ObjectStore, attempt string) {
		if named == "findings.sarif" {
			return
		}
		was := outputKey(f.runner.prefix(), attempt, "findings.sarif")
		body := mustGet(t, objects, was)
		if err := errors.Join(objects.Put(context.Background(), outputKey(f.runner.prefix(), attempt, named), body),
			f.objects.Delete(context.Background(), []string{was})); err != nil {
			t.Error(err)
		}
		resign(t, f, objects, attempt, func(r *Result) {
			for i := range r.Outputs {
				if r.Outputs[i].Kind == KindSarif {
					r.Outputs[i].Name = named
				}
			}
		})
	}
}

// An analysis's SARIF is what you keep for long-tail analysis, and nothing else an attempt leaves is
// read once its result has landed, though a store run beside the cluster filled with it: the
// coordinator keeps the SARIF and the attestation that signed it outside the attempts, and clears the
// attempt. Where each is kept is the coordinator's to name, so a worker naming its SARIF as it likes
// cannot keep it over the attestation.
func TestALandedAttemptKeepsItsSarifAndClearsTheRest(t *testing.T) {
	for _, named := range []string{"findings.sarif", "x/attestation.json"} {
		t.Run(named, func(t *testing.T) {
			f := newFixture(t, analysisWithFindings)
			f.launch.After = sarifNamed(t, f, named)

			out, err := f.runner.Run(context.Background(), task(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}

			if left := objectsUnder(t, f.objects, attemptsPrefix); len(left) != 0 {
				t.Errorf("the landed attempt left %v in the store", left)
			}
			byName, keys := map[string]store.KeptObject{}, map[string]bool{}
			for _, k := range out.Kept {
				byName[k.Name], keys[k.Key] = k, true
			}
			if len(out.Kept) != 2 || len(keys) != 2 || byName["findings.sarif"].Key == "" || byName["attestation.json"].Key == "" {
				t.Fatalf("kept %+v; want the SARIF and the attestation that signed it, apart", out.Kept)
			}
			for _, k := range out.Kept {
				if !strings.HasPrefix(k.Key, keptPrefix+"discovery/") {
					t.Errorf("%s was kept at %s, inside no pool's kept area", k.Name, k.Key)
				}
				body, err := f.objects.Get(context.Background(), k.Key, 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				if digest(body) != k.SHA256 || int64(len(body)) != k.Bytes {
					t.Errorf("%s kept is not what its record names", k.Name)
				}
			}
			want, err := os.ReadFile(cliFindings)
			if err != nil {
				t.Fatal(err)
			}
			if body, _ := f.objects.Get(context.Background(), byName["findings.sarif"].Key, 1<<20); !bytes.Equal(body, want) {
				t.Errorf("the SARIF kept is %d bytes, want the %d the worker signed, as the CLI wrote them", len(body), len(want))
			}
			receipt := receiptOf(t, f.ledger.entries[len(f.ledger.entries)-1])
			if receipt.Verdict != ReceiptAccepted || byName["attestation.json"].SHA256 != receipt.Attestation {
				t.Errorf("the attestation kept is %s, want the one the receipt accepted, %s", byName["attestation.json"].SHA256,
					receipt.Attestation)
			}
		})
	}
}

// A landed test run or session is cleared as a landed analysis is, with the inputs it was handed and
// the reports it made: only the pack stays, which other attempts read by its digest.
func TestALandedTestRunOrSessionLeavesOnlyItsPack(t *testing.T) {
	for name, run := range map[string]func(t *testing.T) *fixture{
		"a test run": func(t *testing.T) *fixture {
			f := testFixture(t, passing(new([]string)))
			root := pack(t)
			if _, err := f.runner.RunTests(context.Background(), root, []string{filepath.Join(root, "test", "A")}); err != nil {
				t.Fatal(err)
			}
			return f
		},
		"a session": func(t *testing.T) *fixture {
			f := sessionFixture(t, changing(new(SessionTask), new([]string)))
			if _, err := f.runSession(t, pack(t), SessionCalls{}); err != nil {
				t.Fatal(err)
			}
			return f
		},
	} {
		t.Run(name, func(t *testing.T) {
			left := objectsUnder(t, run(t).objects, attemptsPrefix)
			for _, key := range left {
				if !strings.Contains(key, "/packs/") {
					t.Errorf("%s landed and left %s", name, key)
				}
			}
			if len(left) == 0 {
				t.Errorf("%s landed and took its pack with it", name)
			}
		})
	}
}

// The pack stays for the attempts after, under attempts/ with them, where the store's lifecycle
// expires what was written a day before. A coordinator runs for days, so a pack it handed over then is
// written again rather than named in a grant after the lifecycle took it.
func TestAPackTheLifecycleWouldHaveTakenIsHandedOverAgain(t *testing.T) {
	f := testFixture(t, passing(new([]string)))
	clock := time.Now()
	f.runner.now = func() time.Time { return clock }
	root := pack(t)
	tests := []string{filepath.Join(root, "test", "A")}
	if _, err := f.runner.RunTests(context.Background(), root, tests); err != nil {
		t.Fatal(err)
	}
	// A day on, the lifecycle has taken everything under attempts/, the pack among it.
	clock = clock.Add(24 * time.Hour)
	if err := f.objects.Delete(context.Background(), objectsUnder(t, f.objects, attemptsPrefix)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.RunTests(context.Background(), root, tests); err != nil {
		t.Errorf("a day after the pack was handed over, a test run answered %v", err)
	}
}

// What was refused is kept as it was left, for whoever diagnoses it, and expires with the attempts.
func TestARefusedAttemptIsLeftAsItWas(t *testing.T) {
	f := newFixture(t, analysisWithFindings)
	f.launch.After = func(objects ObjectStore, attempt string) {
		forge(t, f, objects, attempt, map[string]string{"actual/test/A/A.actual": "select 2\n"})
	}

	if _, err := f.runner.Run(context.Background(), task(), t.TempDir()); err == nil {
		t.Fatal("a result carrying what an analysis does not leave was accepted")
	}

	left := strings.Join(objectsUnder(t, f.objects, attemptsPrefix), " ")
	if !strings.Contains(left, "/attestation.json") || !strings.Contains(left, "/out/findings.sarif") {
		t.Errorf("a refused attempt left %q; want its attestation and outputs kept for diagnosis", left)
	}
	if kept := objectsUnder(t, f.objects, keptPrefix); len(kept) != 0 {
		t.Errorf("a refused attempt's %v were kept", kept)
	}
}
