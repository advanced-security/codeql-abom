package telemetry

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Tracing is where this process sends the traces of the changes worth one, and which those are.
type Tracing struct {
	// Endpoint is an OTLP/HTTP collector, such as http://tempo:4318. Empty traces nothing: no
	// exporter is made and no timeline is held.
	Endpoint string
	// Slow is the lag past which every change is kept; zero keeps none for its lag alone.
	Slow time.Duration
	// Ratio is the share of the other changes kept, from 0 to 1.
	Ratio float64
	// Exporter is where traces go in place of a collector at Endpoint, which must still be named.
	Exporter sdktrace.SpanExporter
}

// spanKeys are the only attributes a span may carry: what a change was and how it went. Never a
// token, a payload or a grant, which is why every attribute is set through spanAttribute.
var spanKeys = map[string]bool{
	"abom.repository": true, "abom.ref": true, "abom.tier": true, "abom.via": true,
	"abom.outcome": true, "abom.attempts": true, "abom.pool": true, "abom.cycle": true,
}

func spanAttribute(key, value string) attribute.KeyValue {
	if !spanKeys[key] {
		panic("telemetry: " + key + " is not an attribute a span may carry")
	}
	return attribute.String(key, value)
}

// newExporter makes the exporter for the collector at endpoint, which is named as
// OTEL_EXPORTER_OTLP_ENDPOINT names one: traces go to its /v1/traces.
func newExporter(ctx context.Context, endpoint string) (sdktrace.SpanExporter, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("tracing: the collector %q is not a URL: %w", endpoint, err)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/v1/traces"
	return otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(u.String()))
}

// maxFollowed bounds the timelines held for changes not yet settled: a job whose rows never settle in
// this process, such as one a restart abandoned, must not hold its timeline for good.
const maxFollowed = 100_000

var tracing struct {
	mu       sync.RWMutex
	provider *sdktrace.TracerProvider
	tracer   trace.Tracer
	slow     time.Duration
	ratio    float64
	followed map[string]*Timeline
}

var traceDecisions = promauto.With(Registry).NewCounterVec(prometheus.CounterOpts{
	Name: "abom_traces_total", Help: "Traces of changes and cycles, kept and sent or dropped by sampling.",
}, []string{"kind", "decision"})

// StartTracing begins sending traces as t says, and answers how to stop, which sends what is held. An
// empty endpoint starts nothing and answers a stop that does nothing.
func StartTracing(ctx context.Context, t Tracing) (func(context.Context) error, error) {
	if t.Endpoint == "" {
		return func(context.Context) error { return nil }, nil
	}
	exporter := t.Exporter
	if exporter == nil {
		made, err := newExporter(ctx, t.Endpoint)
		if err != nil {
			return nil, err
		}
		exporter = made
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "codeql-abom"))))
	tracing.mu.Lock()
	tracing.provider, tracing.tracer = provider, provider.Tracer("github.com/advanced-security/codeql-abom")
	tracing.slow, tracing.ratio, tracing.followed = t.Slow, t.Ratio, map[string]*Timeline{}
	tracing.mu.Unlock()
	return func(ctx context.Context) error {
		tracing.mu.Lock()
		tracing.tracer, tracing.followed = nil, nil
		tracing.mu.Unlock()
		return provider.Shutdown(ctx)
	}, nil
}

// Follow keeps the timeline ctx carries as the one each subject, a queue row's node@ref, is traced
// with when it settles. Nothing is held while tracing is off.
func Follow(ctx context.Context, subjects ...string) {
	tl, _ := ctx.Value(timelineKey{}).(*Timeline)
	tracing.mu.Lock()
	defer tracing.mu.Unlock()
	if tl == nil || tracing.tracer == nil {
		return
	}
	for _, s := range subjects {
		if len(tracing.followed) >= maxFollowed {
			for held := range tracing.followed {
				delete(tracing.followed, held)
				break
			}
		}
		tracing.followed[s] = tl
	}
}

// followed takes the timeline a subject's change was followed with, if any.
func followed(subject string) (trace.Tracer, time.Duration, float64, *Timeline) {
	tracing.mu.Lock()
	defer tracing.mu.Unlock()
	tl := tracing.followed[subject]
	delete(tracing.followed, subject)
	return tracing.tracer, tracing.slow, tracing.ratio, tl
}

// traceSpell sends the trace of a spell that ended, if it is one worth keeping, and answers its ID.
func traceSpell(s Spell) (string, bool) {
	tracer, slow, ratio, tl := followed(s.Subject)
	if tracer == nil {
		return "", false
	}
	keep := slow > 0 && s.Settled.Sub(s.Since) >= slow || s.Outcome == "unavailable" || s.Attempts > 0 ||
		rand.Float64() < ratio
	if !keep {
		traceDecisions.WithLabelValues("change", "dropped").Inc()
		return "", false
	}
	traceDecisions.WithLabelValues("change", "kept").Inc()
	ctx, root := tracer.Start(context.Background(), "change", trace.WithNewRoot(), trace.WithTimestamp(s.Since),
		trace.WithAttributes(spanAttribute("abom.repository", s.Repository), spanAttribute("abom.ref", s.Ref),
			spanAttribute("abom.tier", s.Tier), spanAttribute("abom.via", cmp.Or(s.Via, Unrecorded)),
			spanAttribute("abom.outcome", s.Outcome), spanAttribute("abom.attempts", strconv.Itoa(s.Attempts))))
	if s.Claimed.After(s.Since) {
		child(ctx, tracer, "waiting", "", s.Since, s.Claimed)
	}
	for _, st := range tl.Stages() {
		child(ctx, tracer, st.Pool+": "+st.Stage, st.Pool, st.Start, st.End)
	}
	if open, ok := tl.opened(); ok {
		child(ctx, tracer, open.Pool+": "+open.Stage, open.Pool, open.Start, s.Settled)
	}
	root.End(trace.WithTimestamp(s.Settled))
	return root.SpanContext().TraceID().String(), true
}

func child(ctx context.Context, tracer trace.Tracer, name, pool string, start, end time.Time) {
	options := []trace.SpanStartOption{trace.WithTimestamp(start)}
	if pool != "" {
		options = append(options, trace.WithAttributes(spanAttribute("abom.pool", pool)))
	}
	_, span := tracer.Start(ctx, name, options...)
	span.End(trace.WithTimestamp(end))
}

// TraceCycle sends the trace of one supervisor cycle with a span for each of its stages, which the
// timeline its context carried kept. One a cycle, so every one is kept.
func TraceCycle(cycle int, started, ended time.Time, tl *Timeline) {
	tracing.mu.RLock()
	tracer := tracing.tracer
	tracing.mu.RUnlock()
	if tracer == nil {
		return
	}
	traceDecisions.WithLabelValues("cycle", "kept").Inc()
	ctx, root := tracer.Start(context.Background(), "cycle", trace.WithNewRoot(), trace.WithTimestamp(started),
		trace.WithAttributes(spanAttribute("abom.cycle", strconv.Itoa(cycle))))
	for _, st := range tl.Stages() {
		if st.Pool == "cycle" {
			child(ctx, tracer, st.Stage, "", st.Start, st.End)
		}
	}
	root.End(trace.WithTimestamp(ended))
}
