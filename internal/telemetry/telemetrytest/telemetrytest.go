// Package telemetrytest reads what the process registry would serve, for tests.
package telemetrytest

import (
	"testing"

	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// Sample is one series as a scrape would read it.
type Sample struct {
	// Value is a gauge's or counter's value, or a histogram's sample count.
	Value float64
	// Sum is a histogram's sum of observations.
	Sum float64
	// Found is false when no series carries the labels asked for.
	Found bool
}

// Read finds the first series of name whose labels include every name and value pair given,
// without creating one by asking.
func Read(t testing.TB, name string, labels ...string) Sample {
	t.Helper()
	families, err := telemetry.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
	metrics:
		for _, m := range f.GetMetric() {
			have := map[string]string{}
			for _, p := range m.GetLabel() {
				have[p.GetName()] = p.GetValue()
			}
			for i := 0; i+1 < len(labels); i += 2 {
				if have[labels[i]] != labels[i+1] {
					continue metrics
				}
			}
			switch {
			case m.Gauge != nil:
				return Sample{Value: m.GetGauge().GetValue(), Found: true}
			case m.Counter != nil:
				return Sample{Value: m.GetCounter().GetValue(), Found: true}
			case m.Histogram != nil:
				h := m.GetHistogram()
				return Sample{Value: float64(h.GetSampleCount()), Sum: h.GetSampleSum(), Found: true}
			}
		}
	}
	return Sample{}
}
