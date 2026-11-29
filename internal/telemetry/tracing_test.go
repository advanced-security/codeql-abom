package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// tracingInto starts tracing into memory, keeping spells slower than slow and ratio of the rest.
func tracingInto(t *testing.T, slow time.Duration, ratio float64) *tracetest.InMemoryExporter {
	t.Helper()
	memory := tracetest.NewInMemoryExporter()
	stop, err := StartTracing(context.Background(), Tracing{Endpoint: "http://collector.test:4318", Slow: slow, Ratio: ratio,
		Exporter: memory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stop(context.Background()) })
	return memory
}

func flushed(t *testing.T, memory *tracetest.InMemoryExporter) tracetest.SpanStubs {
	t.Helper()
	tracing.mu.RLock()
	provider := tracing.provider
	tracing.mu.RUnlock()
	if err := provider.ForceFlush(context.Background()); err != nil {
		t.Fatal(err)
	}
	return memory.GetSpans()
}

// A collector is named by its address, as OTEL_EXPORTER_OTLP_ENDPOINT names one, and traces go to its
// /v1/traces beneath whatever path it has: Tempo answers anything else with a 404, and every trace is
// lost while the server runs on as if nothing were wrong.
func TestTracesReachTheTracesPathOfTheCollectorNamed(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.URL.Path != "/otlp/v1/traces" {
			http.NotFound(w, r)
		}
	}))
	defer collector.Close()
	stop, err := StartTracing(context.Background(), Tracing{Endpoint: collector.URL + "/otlp/"})
	if err != nil {
		t.Fatal(err)
	}
	tracing.mu.RLock()
	_, span := tracing.tracer.Start(context.Background(), "cycle")
	tracing.mu.RUnlock()
	span.End()
	if err := stop(context.Background()); err != nil {
		t.Errorf("sending the trace failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(paths, []string{"POST /otlp/v1/traces"}) {
		t.Errorf("the collector was sent %v, want the trace posted to /otlp/v1/traces", paths)
	}
}

// Tracing is off unless an endpoint is named: nothing is traced and nothing is kept, so a server
// nobody pointed at a collector neither sends anything anywhere nor holds timelines for it.
func TestNoEndpointMakesNoExporter(t *testing.T) {
	stop, err := StartTracing(context.Background(), Tracing{Slow: time.Second, Ratio: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer stop(context.Background())
	tl := &Timeline{}
	Follow(WithTimeline(context.Background(), tl), "octo/app@")

	tracing.mu.RLock()
	defer tracing.mu.RUnlock()
	if tracing.tracer != nil || len(tracing.followed) != 0 {
		t.Errorf("with no endpoint a tracer is set (%v) or timelines are held (%d)", tracing.tracer != nil, len(tracing.followed))
	}
}

// A slow change is traced from when ABOM observed it to when it settled, with its wait for a claim
// and every stage its job kept, so the one change behind a p99 shows where it spent its time. A span
// carries only what says what the change was and how it went: never a token, a payload or a grant.
func TestASlowChangeIsTracedThroughEveryStageAndCarriesOnlyAllowedAttributes(t *testing.T) {
	memory := tracingInto(t, time.Minute, 0)
	since := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	tl := &Timeline{}
	ctx := WithTimeline(context.Background(), tl)
	Follow(ctx, "octo/app@main")
	Stage(ctx, "discovery", "pending", since.Add(3*time.Minute), since.Add(4*time.Minute))
	Stage(ctx, "discovery", "evaluate", since.Add(4*time.Minute), since.Add(9*time.Minute))
	Stage(ctx, "analysis", "consume wait", since.Add(9*time.Minute), since.Add(10*time.Minute))
	tl.Open("analysis", "consume", since.Add(10*time.Minute))

	Settled(Spell{Subject: "octo/app@main", Repository: "octo/app", Ref: "main", Tier: "owned", Via: "event",
		Outcome: "analyzed", Since: since, Claimed: since.Add(2 * time.Minute), Settled: since.Add(11 * time.Minute)})

	spans := flushed(t, memory)
	var names []string
	for _, s := range spans {
		names = append(names, s.Name)
		for _, a := range s.Attributes {
			if !spanKeys[string(a.Key)] {
				t.Errorf("span %q carries %s, which no span may", s.Name, a.Key)
			}
		}
	}
	want := []string{"waiting", "discovery: pending", "discovery: evaluate", "analysis: consume wait", "analysis: consume", "change"}
	if !slices.Equal(names, want) {
		t.Fatalf("spans %v, want %v", names, want)
	}
	root := spans[len(spans)-1]
	if !root.StartTime.Equal(since) || !root.EndTime.Equal(since.Add(11*time.Minute)) {
		t.Errorf("the change ran %v to %v, want from when it was observed to when it settled", root.StartTime, root.EndTime)
	}
	for _, s := range spans[:len(spans)-1] {
		if s.Parent.SpanID() != root.SpanContext.SpanID() || s.SpanContext.TraceID() != root.SpanContext.TraceID() {
			t.Errorf("%s is not a child of the change", s.Name)
		}
	}
	if consume := spans[len(spans)-2]; !consume.EndTime.Equal(since.Add(11 * time.Minute)) {
		t.Errorf("the consume still open at the settle ended at %v, want the settle", consume.EndTime)
	}
}

// A fast change that analyzed is kept only by the ratio, while a slow one, one that retried and one
// left unavailable are kept whatever the ratio, since they are the ones somebody will ask about.
func TestSlowFailedAndRetriedChangesAreKeptAndTheRestSampled(t *testing.T) {
	memory := tracingInto(t, time.Hour, 0)
	since := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, s := range []Spell{
		{Subject: "fast", Tier: "direct", Via: "poll", Outcome: "analyzed", Since: since, Settled: since.Add(time.Minute)},
		{Subject: "slow", Tier: "direct", Via: "poll", Outcome: "analyzed", Since: since, Settled: since.Add(2 * time.Hour)},
		{Subject: "retried", Tier: "direct", Via: "poll", Outcome: "analyzed", Attempts: 2, Since: since, Settled: since.Add(time.Minute)},
		{Subject: "gone", Tier: "direct", Via: "poll", Outcome: "unavailable", Since: since, Settled: since.Add(time.Minute)},
	} {
		Settled(s)
	}

	roots := 0
	for _, s := range flushed(t, memory) {
		if s.Name == "change" {
			roots++
		}
	}
	if roots != 3 {
		t.Errorf("kept %d of the four changes, want the slow, the retried and the unavailable", roots)
	}
}

// A kept change's lag is observed with its trace as the exemplar, which is how a slow bucket on a
// dashboard opens the one change in it.
func TestAKeptChangesLagCarriesItsTraceAsAnExemplar(t *testing.T) {
	memory := tracingInto(t, time.Minute, 0)
	since := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	Settled(Spell{Subject: "exemplar", Tier: "transitive", Via: "reconsider", Outcome: "analyzed",
		Since: since, Settled: since.Add(3 * time.Hour)})

	var root string
	for _, s := range flushed(t, memory) {
		if s.Name == "change" {
			root = s.SpanContext.TraceID().String()
		}
	}
	var m dto.Metric
	if err := changeLag.WithLabelValues("transitive", "reconsider", "analyzed").(prometheus.Metric).Write(&m); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, b := range m.GetHistogram().GetBucket() {
		if e := b.GetExemplar(); e != nil {
			for _, l := range e.GetLabel() {
				found = found || l.GetName() == "trace_id" && l.GetValue() == root && root != ""
			}
		}
	}
	if !found {
		t.Errorf("no bucket of the lag carries the kept change's trace %q as an exemplar", root)
	}
}
