package execution

import (
	"testing"

	"github.com/advanced-security/codeql-abom/internal/telemetry/telemetrytest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

// counted reads one series of a counter.
func counted(t *testing.T, vec *prometheus.CounterVec, labels ...string) float64 {
	t.Helper()
	return testutil.ToFloat64(vec.WithLabelValues(labels...))
}

// observed reads how many observations one series of a histogram holds, and their sum.
func observed(t *testing.T, vec *prometheus.HistogramVec, labels ...string) (uint64, float64) {
	t.Helper()
	var m dto.Metric
	if err := vec.WithLabelValues(labels...).(prometheus.Metric).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
}

func gathered(t *testing.T, name string, labels ...string) (float64, bool) {
	s := telemetrytest.Read(t, name, labels...)
	return s.Value, s.Found
}
