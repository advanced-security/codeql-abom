package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// answer is what the fake Prometheus says to one reading: nothing, a value, or a value per label.
type answer func(st step, r reading) []sample

// prometheusAnswering serves Prometheus' instant query API for steps, answering each reading the report
// makes of them as answer says, and failing the test on any query the report does not make.
func prometheusAnswering(t *testing.T, steps []step, answer answer) string {
	t.Helper()
	type asked struct {
		st step
		r  reading
	}
	known := map[string]asked{}
	for _, st := range steps {
		for _, r := range readings(st) {
			known[r.expr+"@"+strconv.FormatInt(r.at, 10)] = asked{st, r}
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		a, ok := known[req.URL.Query().Get("query")+"@"+req.URL.Query().Get("time")]
		if req.URL.Path != "/api/v1/query" || !ok {
			t.Errorf("the report asked %s?%s, which no step reads", req.URL.Path, req.URL.RawQuery)
			http.Error(w, "unknown", http.StatusBadRequest)
			return
		}
		result := []map[string]any{}
		for _, s := range answer(a.st, a.r) {
			result = append(result, map[string]any{"metric": s.labels,
				"value": []any{a.r.at, strconv.FormatFloat(s.value, 'g', -1, 64)}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success",
			"data": map[string]any{"resultType": "vector", "result": result}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func readSteps(t *testing.T, path string) []step {
	t.Helper()
	rows, err := readCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []step
	for _, r := range rows {
		accel, _ := strconv.ParseFloat(r["accel"], 64)
		start, _ := strconv.ParseInt(r["start"], 10, 64)
		end, _ := strconv.ParseInt(r["end"], 10, 64)
		out = append(out, step{name: r["step"], accel: accel, start: start, end: end})
	}
	return out
}

func report(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := run(context.Background(), append([]string{"report"}, args...), &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func golden(t *testing.T, path string) []string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
}

func sameLines(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("the report is %d lines, and the run's was %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			t.Errorf("line %d is\n%s\nwhere the run's was\n%s", i+1, got[i], want[i])
		}
	}
}

// A run without a ramp is summarized from its samples alone, exactly as that run summarized itself.
func TestARunsSummaryIsWhatItsSamplesSay(t *testing.T) {
	dir := filepath.Join("testdata", "flat")
	got := report(t, "summary", "--samples", filepath.Join(dir, "samples.csv"), "--world", "w-93526ae7610a", "--seed", "1",
		"--repos", "100000", "--profile", "infra/tests/kind/profiles/ten-organizations.json", "--image",
		"codeql-abom:dev-9d8861005900", "--latency", "100ms", "--limits", "off", "--deliveries-lost", "0.02",
		"--deliveries-delayed-up-to", "30s")
	prom := prometheusAnswering(t, nil, nil)
	got += report(t, "steps", "--prom", prom, "--steps", filepath.Join(dir, "steps.csv"), "--samples", filepath.Join(dir, "samples.csv"))
	sameLines(t, strings.Split(strings.TrimSuffix(got, "\n"), "\n"), golden(t, filepath.Join(dir, "summary.txt")))
}

// recorded is one step as the ramp's run wrote it to steps.json: what Prometheus answered it.
type recorded struct {
	Step           string      `json:"step"`
	Arriving       *float64    `json:"arriving"`
	Settling       *float64    `json:"settling"`
	Arrived        [2]*float64 `json:"arrived"`
	Settled        [2]*float64 `json:"settled"`
	Backlog        [3]*float64 `json:"backlog"`
	LagP95         [2]*float64 `json:"lag_p95"`
	Oldest         [2]*float64 `json:"oldest"`
	InQueued       *float64    `json:"in_queued"`
	InRunning      *float64    `json:"in_running"`
	TruthStaleP95  *float64    `json:"truth_stale_p95"`
	TruthLagP95    *float64    `json:"truth_lag_p95"`
	Commits        *float64    `json:"commits"`
	LostDeliveries *float64    `json:"lost_deliveries"`
	Use            ordered     `json:"use"`
	MostTime       [][3]any    `json:"most_time"`
}

// ordered is a JSON object's members in the order written, which is the order Prometheus answered.
type ordered []measure

func (o *ordered) UnmarshalJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	if _, err := d.Token(); err != nil {
		return err
	}
	for d.More() {
		name, err := d.Token()
		if err != nil {
			return err
		}
		var v float64
		if err := d.Decode(&v); err != nil {
			return err
		}
		*o = append(*o, measure{name: name.(string), value: v})
	}
	return nil
}

// replay answers each reading as the ramp's Prometheus answered it.
func replay(t *testing.T, path string) answer {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var run struct {
		Steps []recorded `json:"steps"`
	}
	if err := json.Unmarshal(body, &run); err != nil {
		t.Fatal(err)
	}
	by := map[string]recorded{}
	for _, r := range run.Steps {
		by[r.Step] = r
	}
	one := func(v *float64) []sample {
		if v == nil {
			return nil
		}
		return []sample{{value: *v}}
	}
	product := func(a, b *float64) *float64 {
		if a == nil || b == nil {
			return nil
		}
		v := *a * *b
		return &v
	}
	labeled := func(label, suffix string) func(recorded) []sample {
		return func(r recorded) []sample {
			var out []sample
			for _, m := range r.Use {
				if name, ok := strings.CutSuffix(m.name, suffix); ok {
					out = append(out, sample{labels: map[string]string{label: name}, value: m.value})
				}
			}
			return out
		}
	}
	named := func(name string) func(recorded) []sample {
		return func(r recorded) []sample {
			for _, m := range r.Use {
				if m.name == name {
					return []sample{{value: m.value}}
				}
			}
			return nil
		}
	}
	answers := map[string]func(recorded) []sample{
		"arriving":        func(r recorded) []sample { return one(r.Arriving) },
		"settling":        func(r recorded) []sample { return one(r.Settling) },
		"held queued":     func(r recorded) []sample { return one(product(r.InQueued, r.Settling)) },
		"held running":    func(r recorded) []sample { return one(product(r.InRunning, r.Settling)) },
		"truth stale":     func(r recorded) []sample { return one(r.TruthStaleP95) },
		"truth lag":       func(r recorded) []sample { return one(r.TruthLagP95) },
		"commits":         func(r recorded) []sample { return one(r.Commits) },
		"lost deliveries": func(r recorded) []sample { return one(r.LostDeliveries) },
		"slots":           labeled("pool", " slots"),
		"idle":            labeled("pool", " slots left idle while work was queued"),
		"consumer":        labeled("pool", " consumer"),
		"store":           labeled("db_name", " store connections"),
		"tokens":          labeled("pool", " GitHub tokens (p95 seconds)"),
		"limiter":         named("Kubernetes client limiter (p95 seconds)"),
		"pods waiting":    named("analysis nodes (pods waiting for one)"),
		"most time": func(r recorded) []sample {
			var out []sample
			for _, m := range r.MostTime {
				out = append(out, sample{labels: map[string]string{"pool": m[0].(string), "stage": m[1].(string)},
					value: m[2].(float64)})
			}
			return out
		},
	}
	for i := range 3 {
		answers[fmt.Sprintf("backlog %d", i)] = func(r recorded) []sample { return one(r.Backlog[i]) }
	}
	for i := range 2 {
		answers[fmt.Sprintf("arrived %d", i)] = func(r recorded) []sample { return one(r.Arrived[i]) }
		answers[fmt.Sprintf("settled %d", i)] = func(r recorded) []sample { return one(r.Settled[i]) }
		answers[fmt.Sprintf("lag %d", i)] = func(r recorded) []sample { return one(r.LagP95[i]) }
		answers[fmt.Sprintf("oldest %d", i)] = func(r recorded) []sample { return one(r.Oldest[i]) }
	}
	return func(st step, rd reading) []sample {
		a, ok := answers[rd.name]
		if !ok {
			t.Errorf("the ramp's run recorded nothing for %q", rd.name)
			return nil
		}
		return a(by[st.name])
	}
}

// Replayed against what Prometheus answered a ramp's run, the report says what each step did as that
// run said it, and names the knee: the first step whose backlog of changes grew through both its
// halves while changes waited longer.
func TestARampReplayedSaysWhatEachStepDidAndNamesTheKnee(t *testing.T) {
	dir := filepath.Join("testdata", "ramp")
	steps := readSteps(t, filepath.Join(dir, "steps.csv"))
	prom := prometheusAnswering(t, steps, replay(t, filepath.Join(dir, "steps.json")))
	out := filepath.Join(t.TempDir(), "steps.json")
	got := strings.Split(strings.TrimSuffix(report(t, "steps", "--prom", prom, "--steps", filepath.Join(dir, "steps.csv"),
		"--samples", filepath.Join(dir, "samples.csv"), "--out", out), "\n"), "\n")
	want := golden(t, filepath.Join(dir, "summary.txt"))[1:]
	// This run named step 5: its growth test counted too few arrivals, which hid step 4's backlog growing
	// by 267 while the slow changes waited four times as long. Today's test names step 4.
	want[len(want)-1] = "knee: step 4 at 540x, where changes arrived faster than they settled throughout and waits grew; " +
		"full: nothing measured; most used: analysis slots 86%, primary store connections 78%, analysis nodes' CPU 75%; " +
		"analysis slots left idle while work was queued: 14%; most time in discovery/findings"
	sameLines(t, got, want)
	var kept struct {
		Knee  *string `json:"knee"`
		Steps []struct {
			Grew   bool `json:"grew"`
			Longer bool `json:"longer"`
		} `json:"steps"`
	}
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &kept); err != nil || kept.Knee == nil || *kept.Knee != "4" || len(kept.Steps) != len(steps) {
		t.Fatalf("the steps kept name knee %v of %d steps (%v); want step 4 of %d", kept.Knee, len(kept.Steps), err, len(steps))
	}
	for i, s := range kept.Steps {
		if want := i >= 4; s.Grew != want {
			t.Errorf("step %s's backlog grew is kept as %v", steps[i].name, s.Grew)
		}
	}
}

// The knee is the first step past settling whose backlog grew through both halves, by more than what
// arriving and settling vary by alone, while the oldest change or the slow ones waited longer. A value
// Prometheus could not answer is unread, and an unread backlog names no knee.
func TestTheKneeIsTheFirstStepTheBacklogOutgrew(t *testing.T) {
	// Each half of a fifteen-minute step is 450 seconds; the oldest must wait 150 seconds longer. Steps
	// a minute apart ask nothing at the same time, so each answers alone.
	ramp := []step{{name: "settle", start: 0, end: 900}, {name: "1", accel: 60, start: 960, end: 1860},
		{name: "2", accel: 120, start: 1920, end: 2820}}
	type values map[string]float64
	steady := values{"backlog 0": 10, "backlog 1": 10, "backlog 2": 10, "arrived 0": 50, "arrived 1": 50,
		"oldest 0": 60, "oldest 1": 60, "lag 0": 30, "lag 1": 30}
	with := func(base values, changes values) values {
		out := values{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range changes {
			out[k] = v
		}
		return out
	}
	grows := values{"backlog 0": 10, "backlog 1": 40, "backlog 2": 80}
	for _, c := range []struct {
		name  string
		steps map[string]values
		knee  string
	}{
		{"a steady state has no knee", map[string]values{"1": steady, "2": steady}, ""},
		{"a backlog that grows while the oldest waits longer", map[string]values{"1": steady,
			"2": with(with(steady, grows), values{"oldest 1": 211})}, "2"},
		{"a backlog that grows while the slow changes wait longer", map[string]values{"1": steady,
			"2": with(with(steady, grows), values{"lag 1": 38})}, "2"},
		{"the first step it outgrew", map[string]values{"1": with(with(steady, grows), values{"lag 1": 38}),
			"2": with(with(steady, grows), values{"lag 1": 38})}, "1"},
		{"settling is never the knee", map[string]values{"settle": with(with(steady, grows), values{"lag 1": 38}),
			"1": steady, "2": steady}, ""},
		{"a backlog that grows while waits do not", map[string]values{"1": steady, "2": with(steady, grows)}, ""},
		{"waits that grow while the backlog holds", map[string]values{"1": steady,
			"2": with(steady, values{"oldest 1": 400, "lag 1": 300})}, ""},
		{"a backlog that grows by what arrivals vary by", map[string]values{"1": steady,
			"2": with(with(steady, values{"backlog 1": 30, "backlog 2": 60, "arrived 0": 100, "arrived 1": 100}),
				values{"lag 1": 38})}, ""},
		{"a backlog that falls back in its second half", map[string]values{"1": steady,
			"2": with(with(steady, values{"backlog 1": 80, "backlog 2": 70}), values{"lag 1": 38})}, ""},
		{"an unread backlog", map[string]values{"1": steady, "2": with(with(steady, grows), values{"backlog 1": math.NaN(),
			"lag 1": 38})}, ""},
		{"a slow change's wait nobody read", map[string]values{"1": steady,
			"2": with(with(steady, grows), values{"lag 0": math.Inf(1), "lag 1": 38})}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			prom := prometheusAnswering(t, ramp, func(st step, r reading) []sample {
				if v, ok := c.steps[st.name][r.name]; ok {
					return []sample{{value: v}}
				}
				return nil
			})
			var row []stepRow
			for _, st := range ramp {
				row = append(row, measureStep(context.Background(), prometheus{url: prom, client: http.DefaultClient}, st, nil))
			}
			got := ""
			if k := knee(row); k != nil {
				got = k.Step
			}
			if got != c.knee {
				t.Errorf("the knee is step %q, want %q", got, c.knee)
			}
		})
	}
}

// Whatever Prometheus cannot answer is said as unread, never as zero or as a number nobody measured.
func TestWhatPrometheusCannotAnswerIsUnread(t *testing.T) {
	st := step{name: "1", accel: 30, start: 0, end: 600}
	for _, c := range []struct {
		name  string
		serve http.HandlerFunc
	}{
		{"an error", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"error","errorType":"bad_data","error":"parse error"}`))
		}},
		{"a failure", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusBadGateway) }},
		{"nothing", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
		}},
		{"not a number", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"pool":"analysis"},"value":[0,"NaN"]}]}}`))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(c.serve)
			defer srv.Close()
			var out bytes.Buffer
			printStep(measureStep(context.Background(), prometheus{url: srv.URL, client: srv.Client()}, st, nil), &out)
			want := "step 1 at 30x for 10.0 min: unread commits made, changes unread arriving and unread settling; backlog " +
				"unread, unread, unread; lag p95 unread then unread; oldest waiting unread; a change spent unread queued and " +
				"unread running; from the commit: stale p95 unread, caught up p95 unread; lost deliveries unread\n" +
				"  use: unread\n  most time: unread\n"
			if out.String() != want {
				t.Errorf("Prometheus answering %s reads as\n%s", c.name, out.String())
			}
		})
	}
}

// The knee and the dashboards read changes through the chart's recording rules, so a rule they read
// must be one the chart records, and where the knee reads a series no rule records, it counts as
// changes what the rules count: otherwise a panel or a step reads empty, which looks like health.
func TestTheKneeAndDashboardsReadTheChartsRules(t *testing.T) {
	root := filepath.Join("..", "..")
	chart, err := os.ReadFile(filepath.Join(root, "infra", "k8s", "helm", "codeql-abom", "templates", "monitoring.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	recorded := map[string]bool{}
	for _, m := range regexp.MustCompile(`record: (\S+)`).FindAllStringSubmatch(string(chart), -1) {
		recorded[m[1]] = true
	}
	matchers := regexp.MustCompile(`via[=!]~"[^"]*"`).FindAllString(string(chart), -1)
	if len(recorded) == 0 || len(matchers) == 0 {
		t.Fatal("the chart records no rule about changes")
	}
	for _, m := range matchers {
		if m != changes {
			t.Errorf("the chart's rules count %s as changes, and the knee %s", m, changes)
		}
	}
	readers := map[string]string{}
	for _, r := range readings(step{name: "1", start: 0, end: 900}) {
		readers["the knee"] += r.expr + "\n"
	}
	dashboards, err := filepath.Glob(filepath.Join(root, "infra", "k8s", "helm", "codeql-abom", "dashboards", "*.json"))
	if err != nil || len(dashboards) == 0 {
		t.Fatalf("no dashboards (%v)", err)
	}
	for _, path := range dashboards {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		readers[filepath.Base(path)] = string(body)
		if strings.Contains(string(body), "via=~") || strings.Contains(string(body), "via!~") {
			t.Errorf("%s spells out which causes are changes, where the chart's rules say it", filepath.Base(path))
		}
	}
	for who, body := range readers {
		for _, name := range regexp.MustCompile(`abom:[a-z0-9_:]+`).FindAllString(body, -1) {
			if !recorded[name] {
				t.Errorf("%s reads %s, which the chart does not record", who, name)
			}
		}
	}
}
