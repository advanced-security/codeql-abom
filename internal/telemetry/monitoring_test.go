package telemetry

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Grafana's anonymous viewer and Prometheus's admin API, which deletes series and writes snapshots, suit a
// kind cluster reached only by a port-forward from the machine running it. The chart's defaults turn both
// off themselves, so the upstream charts' never decide, and only kind's monitoring overlay turns them on:
// a values file a production install starts from never carries either.
func TestOnlyKindOpensGrafanaToAnonymousViewersOrPrometheusAdminAPI(t *testing.T) {
	root := filepath.Join("..", "..")
	chart := filepath.Join(root, "infra", "k8s", "helm", "codeql-abom", "values.yaml")
	overlay := filepath.Join(root, "infra", "tests", "kind", "monitoring", "values.yaml")
	settings := map[string][]string{
		"Grafana's anonymous viewer": {"kube-prometheus-stack", "grafana", "grafana.ini", "auth.anonymous", "enabled"},
		"Prometheus's admin API":     {"kube-prometheus-stack", "prometheus", "prometheusSpec", "enableAdminAPI"},
	}
	var files []string
	err := filepath.WalkDir(filepath.Join(root, "infra"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "values.yaml" {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(files, chart) || !slices.Contains(files, overlay) {
		t.Fatalf("the chart's values or kind's monitoring overlay is not among %v", files)
	}
	for _, path := range files {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var values map[string]any
		if err := yaml.Unmarshal(body, &values); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for name, keys := range settings {
			value, set := lookup(values, keys)
			switch {
			case path == overlay && value != true:
				t.Errorf("%s does not turn on %s at %s, so nothing shows where the chart reads it", path, name, strings.Join(keys, "."))
			case path != overlay && value == true:
				t.Errorf("%s turns on %s, which only kind's monitoring overlay may", path, name)
			case path == chart && (!set || value != false):
				t.Errorf("%s leaves %s to the upstream chart (%s is %v)", path, name, strings.Join(keys, "."), value)
			}
		}
	}
}

// lookup is the value at keys in a values file, and whether the file sets it at all.
func lookup(values map[string]any, keys []string) (any, bool) {
	var at any = values
	for _, key := range keys {
		m, ok := at.(map[string]any)
		if !ok {
			return nil, false
		}
		if at, ok = m[key]; !ok {
			return nil, false
		}
	}
	return at, true
}
