package supervisor

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/advanced-security/codeql-abom/internal/telemetry/telemetrytest"
)

func cycleStage(t *testing.T, stage string) (uint64, float64) {
	t.Helper()
	return stageOf(t, "cycle", stage)
}

func stageOf(t *testing.T, pool, stage string) (uint64, float64) {
	s := telemetrytest.Read(t, "abom_stage_seconds", "pool", pool, "stage", stage)
	return uint64(s.Value), s.Sum
}

// Every stage of a cycle is timed, so a cycle that grows longer as the organization does says which
// stage grew: reading the organization, claiming and analyzing, deriving, or probing what moved.
func TestEveryStageOfACycleIsTimed(t *testing.T) {
	sup, _ := newSupervisor(t)
	queueOne(t, sup, "actions/checkout", 1)
	stages := []string{"reclaim", "organization", "reobserve", "expand", "advisories", "queue", "sweep",
		"aggregates", "rescore", "completeness", "recheck", "reprobe"}
	before := map[string]uint64{}
	for _, stage := range stages {
		before[stage], _ = cycleStage(t, stage)
	}

	runOneCycle(sup)

	for _, stage := range stages {
		if n, _ := cycleStage(t, stage); n-before[stage] != 1 {
			t.Errorf("the %s stage was timed %d times in one cycle, want once", stage, n-before[stage])
		}
	}
}

// A rebuild costs the whole graph and grows with the crawl, so each of its steps is timed to say which
// grows. An incremental derivation's are too, since it reads the whole graph to find what changed.
func TestEveryStepOfDerivingReachIsTimed(t *testing.T) {
	sup, _ := newSupervisor(t)
	queueOne(t, sup, "actions/checkout", 1)
	counted := func(pool string, steps []string) map[string]uint64 {
		out := map[string]uint64{}
		for _, step := range steps {
			out[step], _ = stageOf(t, pool, step)
		}
		return out
	}
	rebuild := []string{"classify", "references", "containment", "load", "advisories", "walk", "reach",
		"exposure", "facts", "mark"}
	derive := []string{"containment", "load", "advisories", "inputs", "reach", "exposure", "facts"}
	before := counted("rebuild", rebuild)

	// The first cycle rebuilds reach, which nothing has measured; the next derives what changed.
	runOneCycle(sup)
	for step, n := range counted("rebuild", rebuild) {
		if n-before[step] != 1 {
			t.Errorf("the rebuild's %s step was timed %d times; want once", step, n-before[step])
		}
	}
	before = counted("derive", derive)
	queueOne(t, sup, "actions/setup-go", 1)
	runOneCycle(sup)
	for step, n := range counted("derive", derive) {
		if n-before[step] != 1 {
			t.Errorf("the incremental derivation's %s step was timed %d times; want once", step, n-before[step])
		}
	}
}

// A cycle is traced with a span for each of its stages, so a slow cycle opens on the stage that made
// it slow rather than on a total.
func TestACycleIsTracedStageByStage(t *testing.T) {
	memory := tracetest.NewInMemoryExporter()
	stop, err := telemetry.StartTracing(context.Background(), telemetry.Tracing{Endpoint: "memory", Exporter: kept{memory}})
	if err != nil {
		t.Fatal(err)
	}
	sup, _ := newSupervisor(t)
	queueOne(t, sup, "actions/checkout", 1)

	runOneCycle(sup)
	if err := stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	var root tracetest.SpanStub
	for _, s := range memory.GetSpans() {
		if s.Name == "cycle" {
			root = s
		}
	}
	stages := map[string]bool{}
	for _, s := range memory.GetSpans() {
		if s.Parent.SpanID() == root.SpanContext.SpanID() && root.SpanContext.IsValid() {
			stages[s.Name] = true
		}
	}
	for _, want := range []string{"reclaim", "organization", "expand", "aggregates", "recheck"} {
		if !stages[want] {
			t.Errorf("the cycle's trace has no %s span: %v", want, stages)
		}
	}
}

type kept struct{ *tracetest.InMemoryExporter }

func (kept) Shutdown(context.Context) error { return nil }
