package telemetry

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var seriesName = regexp.MustCompile(`\babom_[a-z0-9_]+`)

// A dashboard, a rule or the stress harness reading a series ABOM no longer exports draws an empty
// panel and an alert that never fires, which look exactly like good health: every abom_ name they read
// is one the code declares, a histogram's or counter's own suffixes aside. abom-sim's report reads the
// run's series, so it is a reader, and declares none.
func TestEverySeriesTheDashboardsRulesAndHarnessReadIsDeclared(t *testing.T) {
	root := filepath.Join("..", "..")
	abomSim := filepath.Join(root, "cmd", "abom-sim")
	declared := map[string]bool{}
	var readers []string
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			if filepath.Dir(path) == abomSim {
				readers = append(readers, path)
				return nil
			}
			body, err := os.ReadFile(path)
			for _, name := range seriesName.FindAllString(string(body), -1) {
				declared[name] = true
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	dashboards, err := filepath.Glob(filepath.Join(root, "infra", "k8s", "helm", "codeql-abom", "dashboards", "*.json"))
	if err != nil || len(dashboards) == 0 || len(readers) == 0 {
		t.Fatalf("no dashboards or abom-sim report to check (%v)", err)
	}
	readers = append(append(readers, dashboards...), filepath.Join(root, "infra", "k8s", "helm", "codeql-abom", "templates", "monitoring.yaml"),
		filepath.Join(root, "infra", "tests", "kind", "stress.sh"))
	for _, path := range readers {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var unknown []string
		for _, name := range seriesName.FindAllString(string(body), -1) {
			if !exported(declared, name) && !slices.Contains(unknown, name) {
				unknown = append(unknown, name)
			}
		}
		if len(unknown) > 0 {
			t.Errorf("%s reads %v, which nothing declares", path, unknown)
		}
	}
}

func exported(declared map[string]bool, name string) bool {
	if declared[name] {
		return true
	}
	for _, suffix := range []string{"_bucket", "_sum", "_count", "_total", "_created"} {
		if base, ok := strings.CutSuffix(name, suffix); ok && declared[base] {
			return true
		}
	}
	return false
}

// releaseSeries is a series one release of the chart exports, with the selector that follows it: the
// coordinator's own and its egress proxy's, which the ServiceMonitor labels with their Service.
var releaseSeries = regexp.MustCompile(`\b(abom:[a-z0-9_:]+|abom_[a-z0-9_]+|go_sql_[a-z0-9_]+)(\{[^}]*\})?`)

// Releases sharing a Prometheus are told apart by namespace and Service, as the chart's rules read
// them: a dashboard summing every release's series draws numbers no one release has.
func TestEveryDashboardReadsOneRelease(t *testing.T) {
	dashboards, err := filepath.Glob(filepath.Join("..", "..", "infra", "k8s", "helm", "codeql-abom", "dashboards", "*.json"))
	if err != nil || len(dashboards) == 0 {
		t.Fatalf("no dashboards to check (%v)", err)
	}
	expr := regexp.MustCompile(`"expr": "((?:[^"\\]|\\.)*)"`)
	for _, path := range dashboards {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range expr.FindAllStringSubmatch(string(body), -1) {
			query := strings.ReplaceAll(m[1], `\"`, `"`)
			for _, s := range releaseSeries.FindAllStringSubmatch(query, -1) {
				if strings.HasPrefix(s[1], "abom_sim_") {
					continue
				}
				if !strings.Contains(s[2], `namespace="$namespace"`) || !strings.Contains(s[2], `service="$service`) {
					t.Errorf("%s reads %s from every release: %s", filepath.Base(path), s[1], query)
				}
			}
		}
	}
}
