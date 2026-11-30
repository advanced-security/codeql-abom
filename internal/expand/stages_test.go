package expand

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/advanced-security/codeql-abom/internal/telemetry/telemetrytest"
)

func stageCount(t *testing.T, pool, stage string) uint64 {
	return uint64(telemetrytest.Read(t, "abom_stage_seconds", "pool", pool, "stage", stage).Value)
}

// A worker times each stage of its analysis into the timeline it signs, so the coordinator can say
// whether clones, database builds or queries are what holds the crawl back.
func TestAWorkerTimesItsCheckoutDatabaseAndEvaluation(t *testing.T) {
	h := newHarness(t)
	worker := &Expander{Fetcher: h, Builder: h, CodeQL: h, Decode: h.decode}
	var stages []string
	h.expander.Remote = remoteFunc(func(ctx context.Context, task RemoteTask, dir string) (RemoteOutput, error) {
		tl := &telemetry.Timeline{}
		out, err := worker.AnalyzeTask(telemetry.WithTimeline(ctx, tl), task, dir)
		for _, s := range tl.Stages() {
			stages = append(stages, s.Stage)
		}
		return out, err
	})
	h.enqueue(item("gradle", "actions", "setup-gradle", 1))

	h.run(10)

	if want := []string{"checkout", "database", "evaluate"}; !slices.Equal(stages, want) {
		t.Errorf("the worker timed %v, want %v", stages, want)
	}
}

// An analysis run here times the same stages, under the pool that ran it.
func TestAnAnalysisRunHereTimesItsStages(t *testing.T) {
	h := newHarness(t)
	before := map[string]uint64{}
	for _, stage := range []string{"checkout", "database", "evaluate", "claim"} {
		before[stage] = stageCount(t, "analysis", stage)
	}
	h.enqueue(item("gradle", "actions", "setup-gradle", 1))

	h.run(10)

	for stage, n := range before {
		if got := stageCount(t, "analysis", stage); stage != "claim" && got-n != 1 || stage == "claim" && got == n {
			t.Errorf("the %s stage was timed %d times, want it timed", stage, got-n)
		}
	}
}

// A change a job settles is traced through the stages that job went through: the analysis, the wait
// for the consumer and the consuming, under one root dated from when the change was observed.
func TestAChangeIsTracedThroughTheStagesOfTheJobThatSettledIt(t *testing.T) {
	memory := tracetest.NewInMemoryExporter()
	stop, err := telemetry.StartTracing(context.Background(), telemetry.Tracing{
		Endpoint: "memory", Exporter: keptOnShutdown{memory}, Slow: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.enqueue(item("gradle", "actions", "setup-gradle", 1))

	h.run(10)
	if err := stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	var root tracetest.SpanStub
	children := map[string]bool{}
	for _, s := range memory.GetSpans() {
		if s.Name == "change" {
			root = s
		}
	}
	for _, s := range memory.GetSpans() {
		if s.Parent.SpanID() == root.SpanContext.SpanID() && s.SpanContext.TraceID() == root.SpanContext.TraceID() {
			children[s.Name] = true
		}
	}
	repository := ""
	for _, a := range root.Attributes {
		if a.Key == "abom.repository" {
			repository = a.Value.AsString()
		}
	}
	if repository != "gradle/actions" {
		t.Fatalf("no change of gradle/actions was traced: %v", memory.GetSpans())
	}
	for _, want := range []string{"analysis: checkout", "analysis: database", "analysis: evaluate",
		"analysis: consume wait", "analysis: consume"} {
		if !children[want] {
			t.Errorf("the change's trace has no %q span: %v", want, children)
		}
	}
}

// keptOnShutdown keeps what the exporter holds when tracing stops, which flushes and then shuts down.
type keptOnShutdown struct{ *tracetest.InMemoryExporter }

func (keptOnShutdown) Shutdown(context.Context) error { return nil }

// An attempt handed to a worker times its admission, the read of whether the repository may be read
// there, because it waits on the REST limiter the setup readings share.
func TestAnAttemptHandedToAWorkerTimesItsAdmission(t *testing.T) {
	h, _ := remoteHarness(t)
	before := stageCount(t, "analysis", "admit")
	h.enqueue(item("gradle", "actions", "setup-gradle", 1))

	h.run(10)

	if got := stageCount(t, "analysis", "admit"); got-before != 1 {
		t.Errorf("the admission was timed %d times, want once", got-before)
	}
}
