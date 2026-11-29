package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// runReport writes a stress run's summary: what its samples say, and what each step of its load did.
func runReport(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "summary":
			return reportSummary(args[1:], stdout, stderr)
		case "steps":
			return reportSteps(ctx, args[1:], stdout, stderr)
		}
	}
	return errors.New("usage: abom-sim report summary|steps [flags]")
}

// reportSummary says what a run's samples measured: how long the coordinator took to answer, how full
// its slots and the analysis nodes were, and how many analyses an hour it made.
func reportSummary(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("report summary", flag.ContinueOnError)
	fs.SetOutput(stderr)
	samples := fs.String("samples", "", "the run's samples.csv (required)")
	about := map[string]*string{}
	for _, name := range []string{"world", "seed", "repos", "profile", "image", "latency", "limits", "deliveries-lost",
		"deliveries-delayed-up-to"} {
		about[name] = fs.String(name, "", "the run's "+name+", as it names it")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	rows, err := readCSV(*samples)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "world %s (seed %s, %s repositories, profile %s, GitHub answering after %s with limits %s, losing %s "+
		"of deliveries and holding the rest up to %s) analyzed by %s\n", *about["world"], *about["seed"], *about["repos"],
		*about["profile"], *about["latency"], *about["limits"], *about["deliveries-lost"], *about["deliveries-delayed-up-to"],
		*about["image"])
	summarize(rows, stdout)
	return nil
}

func summarize(rows []map[string]string, out io.Writer) {
	for _, col := range []string{"summary_seconds", "status_seconds", "graph_seconds"} {
		answers(rows, col, out)
	}
	ran := slotUse(rows, out)
	coreUse(rows, out)
	if !ran {
		fmt.Fprintln(out, "NO ANALYSIS JOB RAN: nothing in this run was measured under load")
	}
	fmt.Fprintln(out, "most Jobs running at once:", most(rows, "jobs_running"))
	fmt.Fprintln(out, "most worker pods pending at once:", most(rows, "pods_pending"))
	analysesAnHour(rows, out)
	if len(rows) == 0 {
		fmt.Fprintln(out, "coordinator restarts: unknown")
		return
	}
	last := rows[len(rows)-1]
	fmt.Fprintln(out, "coordinator restarts:", last["coordinator_restarts"])
	if restarts := last["simulator_restarts"]; restarts != "" && restarts != "0" {
		fmt.Fprintln(out, "THE SIMULATOR RESTARTED: its clock began again at the anchor and its record of what landed was lost")
	}
}

// answers says how long the coordinator took to answer one column's request.
func answers(rows []map[string]string, col string, out io.Writer) {
	v, failed := numbers(rows, col), 0
	for _, r := range rows {
		if strings.Contains(r[col], "fail") {
			failed++
		}
	}
	if len(v) == 0 {
		fmt.Fprintf(out, "%s: never answered in %d samples\n", col, len(rows))
		return
	}
	slices.Sort(v)
	fmt.Fprintf(out, "%s: median %.3fs, p95 %.3fs, max %.3fs, %d unanswered of %d\n", col, median(v), p95(v),
		v[len(v)-1], failed, len(rows))
}

// slotUse says how full the slots were, and whether any analysis Job ran at all.
func slotUse(rows []map[string]string, out io.Writer) (ran bool) {
	var busy []float64
	for _, r := range rows {
		running, ok := count(r["jobs_running"])
		ran = ran || (ok && running > 0)
		if slots, isSlots := count(r["concurrency"]); ok && isSlots && slots > 0 {
			busy = append(busy, float64(running)/float64(slots))
		}
	}
	if len(busy) > 0 {
		fmt.Fprintf(out, "Jobs running against slots: mean %s, most %s\n", percent(mean(busy)), percent(slices.Max(busy)))
	}
	return ran
}

// coreUse says how much of the cores the analysis nodes offer were used, and how busy the host was.
func coreUse(rows []map[string]string, out io.Writer) {
	used, offered, host := numbers(rows, "analysis_cores"), numbers(rows, "analysis_offered"), numbers(rows, "host_busy")
	if len(used) > 0 && len(offered) > 0 {
		share := make([]float64, len(used))
		for i, u := range used {
			share[i] = u / offered[0]
		}
		slices.Sort(share)
		fmt.Fprintf(out, "analysis nodes used %.1f of %.0f cores they offer: mean %s, p95 %s\n", mean(used), offered[0],
			percent(mean(share)), percent(p95(share)))
	}
	if len(host) > 0 {
		slices.Sort(host)
		fmt.Fprintf(out, "host CPU busy: mean %.0f%%, p95 %.0f%%\n", mean(host), p95(host))
	}
}

func analysesAnHour(rows []map[string]string, out io.Writer) {
	type progress struct{ at, analyzed int }
	var done []progress
	for _, r := range rows {
		analyzed, ok := count(r["analyzed"])
		at, err := strconv.Atoi(r["elapsed"])
		if ok && err == nil {
			done = append(done, progress{at, analyzed})
		}
	}
	if len(done) < 2 || done[len(done)-1].at <= done[0].at {
		return
	}
	analyzed := 0
	for i := 1; i < len(done); i++ {
		// The count is the coordinator's own, so a restart starts it again: a fall is a new count, not a loss.
		if then, now := done[i-1].analyzed, done[i].analyzed; now < then {
			analyzed += now
		} else {
			analyzed += now - then
		}
	}
	fmt.Fprintf(out, "analyses an hour: %.0f\n", float64(analyzed)/float64(done[len(done)-1].at-done[0].at)*3600)
}

// count reads a column holding a count, which a sample that could not be read leaves empty.
func count(s string) (int, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func most(rows []map[string]string, col string) string {
	best, ok := 0, false
	for _, r := range rows {
		if n, isCount := count(r[col]); isCount && (!ok || n > best) {
			best, ok = n, true
		}
	}
	if !ok {
		return "unknown"
	}
	return strconv.Itoa(best)
}

// numbers are a column's readable values, in sample order.
func numbers(rows []map[string]string, col string) []float64 {
	var out []float64
	for _, r := range rows {
		if v, err := strconv.ParseFloat(strings.TrimSpace(r[col]), 64); err == nil {
			out = append(out, v)
		}
	}
	return out
}

func median(sorted []float64) float64 {
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func p95(sorted []float64) float64 {
	return sorted[min(len(sorted)-1, int(float64(len(sorted))*0.95))]
}

// mean is exact before it is rounded, so a share on the edge of a whole percent rounds the same way
// whatever order the samples came in.
func mean(v []float64) float64 {
	sum := new(big.Float).SetPrec(2048)
	for _, x := range v {
		sum.Add(sum, big.NewFloat(x))
	}
	m, _ := sum.Quo(sum, new(big.Float).SetInt64(int64(len(v)))).Float64()
	return m
}

func percent(v float64) string { return fmt.Sprintf("%.0f%%", v*100) }

// rounded is v to digits decimal places, ties to even, as the run's JSON keeps it.
func rounded(v float64, digits int) float64 {
	r, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'f', digits, 64), 64)
	return r
}

func short(v float64) string { return strconv.FormatFloat(v, 'g', 6, 64) }

func readCSV(path string) ([]map[string]string, error) {
	if path == "" {
		return nil, errors.New("name the CSV to read")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	records, err := r.ReadAll()
	if err != nil || len(records) == 0 {
		return nil, cmp.Or(err, fmt.Errorf("%s holds no header", path))
	}
	rows := make([]map[string]string, 0, len(records)-1)
	for _, rec := range records[1:] {
		row := map[string]string{}
		for i, name := range records[0] {
			if i < len(rec) {
				row[name] = rec[i]
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// changes are what the chart's recording rules count as changes: what a webhook, the poller or the
// sweep noticed, and not a first crawl or ABOM's own requeue.
const changes = `via=~"event|poll|sweep"`

// step is one stretch of a run's load: the clock at one rate, from start to end.
type step struct {
	name       string
	accel      float64
	start, end int64
}

// span is how far back a step's rates and its halves look.
func (st step) span() (d, h int64) {
	d = max(st.end-st.start, 60)
	return d, d / 2
}

// reading is one question a step asks Prometheus, at a time, about a value or a value per label.
type reading struct {
	name string
	expr string
	at   int64
	by   string
}

// readings are what a step asks: whether changes were settled as fast as they arrived, how long they
// waited, and what was full while they did.
func readings(st step) []reading {
	d, h := st.span()
	s, mid, e := st.start, st.start+h, st.end
	rs := []reading{
		{name: "arriving", expr: fmt.Sprintf(`avg_over_time(abom:changes_arriving:rate5m[%ds])`, d), at: e},
		{name: "settling", expr: fmt.Sprintf(`avg_over_time(abom:changes_settling:rate5m[%ds])`, d), at: e},
		{name: "held queued", expr: fmt.Sprintf(`avg_over_time(sum(abom_changes_pending{%s,state="queued"})[%ds:15s])`, changes, d), at: e},
		{name: "held running", expr: fmt.Sprintf(`avg_over_time(sum(abom_changes_pending{%s,state="running"})[%ds:15s])`, changes, d), at: e},
		{name: "truth stale", expr: `abom_sim_staleness_seconds{quantile="0.95"}`, at: e},
		{name: "truth lag", expr: fmt.Sprintf(`histogram_quantile(0.95, sum by (le) (increase(abom_sim_change_lag_seconds_bucket[%ds])))`, d), at: e},
		{name: "commits", expr: fmt.Sprintf(`sum(increase(abom_sim_commits_total[%ds]))/%d`, d, d), at: e},
		{name: "lost deliveries", expr: fmt.Sprintf(`sum(increase(abom_sim_events_total{outcome!="sent"}[%ds]))`, d), at: e},
		{name: "slots", by: "pool", at: e, expr: fmt.Sprintf(
			`avg_over_time((sum by (pool) (abom_pool_busy) / sum by (pool) (abom_pool_slots))[%ds:15s])`, d)},
		// A slot left idle while work waits is lost to how work is claimed, not to a lack of capacity.
		{name: "idle", by: "pool", at: e, expr: fmt.Sprintf(`avg_over_time(((sum by (pool) (abom_pool_slots) - sum by (pool) `+
			`(abom_pool_busy)) / sum by (pool) (abom_pool_slots) and on () (sum(abom_changes_pending{state="queued"}) > 0))[%ds:15s])`, d)},
		{name: "consumer", by: "pool", at: e, expr: fmt.Sprintf(`sum by (pool) (increase(abom_pool_consume_seconds_sum[%ds]))/%d`, d, d)},
		{name: "store", by: "db_name", at: e, expr: fmt.Sprintf(`avg_over_time((sum by (db_name) (go_sql_in_use_connections) / `+
			`sum by (db_name) (go_sql_max_open_connections))[%ds:15s])`, d)},
		{name: "limiter", at: e, expr: fmt.Sprintf(
			`histogram_quantile(0.95, sum by (le) (increase(abom_kube_rate_limiter_seconds_bucket[%ds])))`, d)},
		{name: "tokens", by: "pool", at: e, expr: fmt.Sprintf(
			`histogram_quantile(0.95, sum by (le, pool) (increase(abom_token_wait_seconds_bucket[%ds])))`, d)},
		{name: "pods waiting", at: e, expr: fmt.Sprintf(
			`avg_over_time(sum(kube_pod_status_phase{namespace="abom",phase="Pending"})[%ds:15s])`, d)},
		{name: "most time", by: "pool,stage", at: e, expr: fmt.Sprintf(
			`topk(3, sum by (pool, stage) (increase(abom_stage_seconds_sum{pool!="cycle"}[%ds])))`, d)},
	}
	for i, at := range []int64{s, mid, e} {
		rs = append(rs, reading{name: fmt.Sprintf("backlog %d", i), expr: fmt.Sprintf(`sum(abom_changes_pending{%s})`, changes), at: at})
	}
	for i, at := range []int64{mid, e} {
		rs = append(rs,
			reading{name: fmt.Sprintf("arrived %d", i), expr: fmt.Sprintf(`avg_over_time(abom:changes_arriving:rate5m[%ds]) * %d`, h, h), at: at},
			reading{name: fmt.Sprintf("settled %d", i), expr: fmt.Sprintf(`avg_over_time(abom:changes_settling:rate5m[%ds]) * %d`, h, h), at: at},
			reading{name: fmt.Sprintf("lag %d", i), at: at, expr: fmt.Sprintf(
				`histogram_quantile(0.95, sum by (le) (increase(abom_change_lag_seconds_bucket{%s}[%ds])))`, changes, h)},
			reading{name: fmt.Sprintf("oldest %d", i), expr: `abom:changes_oldest_pending_seconds`, at: at})
	}
	return rs
}

// measure is one measurement of what was full, and whether it was full enough to hold changes back.
type measure struct {
	name  string
	value float64
	full  bool
}

// mostTime is a pool's stage and the seconds it held in a step.
type mostTime struct {
	pool, stage string
	seconds     float64
}

func (m mostTime) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{m.pool, m.stage, m.seconds})
}

// stepRow is what one step measured; a nil value is one Prometheus did not answer.
type stepRow struct {
	Step           string      `json:"step"`
	Accel          float64     `json:"accel"`
	Minutes        float64     `json:"minutes"`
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
	Use            measures    `json:"use"`
	MostTime       []mostTime  `json:"most_time"`
	Grew           bool        `json:"grew"`
	Longer         bool        `json:"longer"`
}

// measures keep the order they were read in, which breaks ties between equally full ones.
type measures []measure

func (ms measures) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range ms {
		if i > 0 {
			b.WriteByte(',')
		}
		name, _ := json.Marshal(m.name)
		fmt.Fprintf(&b, "%s:%s", name, strconv.FormatFloat(m.value, 'g', -1, 64))
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// prometheus answers instant queries over its HTTP API.
type prometheus struct {
	url    string
	client *http.Client
}

// sample is one series of an instant vector.
type sample struct {
	labels map[string]string
	value  float64
}

// vector is what Prometheus answered expr at a time, or nothing where it could not answer.
func (p prometheus) vector(ctx context.Context, expr string, at int64) []sample {
	var body struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	q := url.Values{"query": {expr}, "time": {strconv.FormatInt(at, 10)}}
	if call(ctx, p.client, http.MethodGet, p.url+"/api/v1/query?"+q.Encode(), nil, &body) != nil || body.Status != "success" {
		return nil
	}
	var out []sample
	for _, r := range body.Data.Result {
		text, _ := r.Value[1].(string)
		if v, err := strconv.ParseFloat(text, 64); err == nil {
			out = append(out, sample{labels: r.Metric, value: v})
		}
	}
	return out
}

// measureStep reads one step from Prometheus, and the analysis nodes' CPU from the run's own samples.
func measureStep(ctx context.Context, p prometheus, st step, cpu []cpuSample) stepRow {
	row := stepRow{Step: st.name, Accel: st.accel, Minutes: rounded(float64(st.end-st.start)/60, 1)}
	scalars := map[string]*float64{}
	vectors := map[string][]sample{}
	for _, r := range readings(st) {
		got := p.vector(ctx, r.expr, r.at)
		if r.by != "" {
			vectors[r.name] = got
			continue
		}
		// A value nobody could have measured, as a quantile of nothing is, is unread rather than a number.
		if len(got) > 0 && !math.IsNaN(got[0].value) && !math.IsInf(got[0].value, 0) {
			v := got[0].value
			scalars[r.name] = &v
		}
	}
	row.Arriving, row.Settling = scalars["arriving"], scalars["settling"]
	for i := range 3 {
		row.Backlog[i] = scalars[fmt.Sprintf("backlog %d", i)]
	}
	for i := range 2 {
		row.Arrived[i], row.Settled[i] = scalars[fmt.Sprintf("arrived %d", i)], scalars[fmt.Sprintf("settled %d", i)]
		row.LagP95[i], row.Oldest[i] = scalars[fmt.Sprintf("lag %d", i)], scalars[fmt.Sprintf("oldest %d", i)]
	}
	// Little's law: rows waiting in a state over the rate they settle is how long a change spends in it.
	littles := func(held *float64) *float64 {
		if held == nil || row.Settling == nil || *row.Settling == 0 {
			return nil
		}
		v := *held / *row.Settling
		return &v
	}
	row.InQueued, row.InRunning = littles(scalars["held queued"]), littles(scalars["held running"])
	row.TruthStaleP95, row.TruthLagP95 = scalars["truth stale"], scalars["truth lag"]
	row.Commits, row.LostDeliveries = scalars["commits"], scalars["lost deliveries"]
	row.Use = fullness(st, scalars, vectors, cpu)
	row.MostTime = []mostTime{}
	for _, s := range vectors["most time"] {
		if !math.IsNaN(s.value) {
			row.MostTime = append(row.MostTime, mostTime{pool: s.labels["pool"], stage: s.labels["stage"],
				seconds: math.RoundToEven(s.value)})
		}
	}
	_, h := st.span()
	row.Grew, row.Longer = verdict(row, h)
	return row
}

// fullness is what each pool, store connection, client limit and node was used, and whether that was
// enough to hold changes back.
func fullness(st step, scalars map[string]*float64, vectors map[string][]sample, cpu []cpuSample) measures {
	var out measures
	use := func(name string, v, threshold float64) {
		out = append(out, measure{name: name, value: rounded(v, 3), full: v >= threshold})
	}
	each := func(reading, label, suffix string, threshold float64) {
		for _, s := range vectors[reading] {
			if !math.IsNaN(s.value) {
				use(s.labels[label]+suffix, s.value, threshold)
			}
		}
	}
	each("slots", "pool", " slots", 0.95)
	each("idle", "pool", " slots left idle while work was queued", 0.1)
	each("consumer", "pool", " consumer", 0.9)
	each("store", "db_name", " store connections", 0.9)
	if v := scalars["limiter"]; v != nil {
		use("Kubernetes client limiter (p95 seconds)", *v, 1)
	}
	each("tokens", "pool", " GitHub tokens (p95 seconds)", 1)
	if v := scalars["pods waiting"]; v != nil {
		use("analysis nodes (pods waiting for one)", *v, 1)
	}
	sum, n := 0.0, 0
	for _, c := range cpu {
		if st.start <= c.at && c.at <= st.end && c.offered != 0 {
			sum, n = sum+c.cores/c.offered, n+1
		}
	}
	if n > 0 {
		use("analysis nodes' CPU", sum/float64(n), 0.9)
	}
	return out
}

// verdict is whether a step's backlog grew, and whether changes waited longer, over halves of h
// seconds. A step can fill as it begins, so the backlog must grow in both halves, and over the step by
// more than three deviations of what arriving and settling vary by alone; the oldest change must have
// waited a third of the half longer, or the slow changes a quarter longer. A steady state meets
// neither, a growing backlog both.
func verdict(row stepRow, h int64) (grew, longer bool) {
	b, lag, old := row.Backlog, row.LagP95, row.Oldest
	arrived := 0.0
	for _, a := range row.Arrived {
		if a != nil {
			arrived += *a
		}
	}
	grew = b[0] != nil && b[1] != nil && b[2] != nil && *b[0] < *b[1] && *b[1] < *b[2] &&
		*b[2]-*b[0] > max(5, 3*math.Sqrt(2*arrived))
	longer = (old[0] != nil && old[1] != nil && *old[1]-*old[0] > float64(h)/3) ||
		(lag[0] != nil && lag[1] != nil && *lag[1] > 1.25**lag[0])
	return grew, longer
}

// cpuSample is what the analysis nodes used of what they offer, as one sample read it.
type cpuSample struct {
	at             int64
	cores, offered float64
}

func cpuSamples(rows []map[string]string) []cpuSample {
	var out []cpuSample
	for _, r := range rows {
		at, err := time.Parse("2006-01-02T15:04:05Z", r["time"])
		cores, errCores := strconv.ParseFloat(r["analysis_cores"], 64)
		offered, errOffered := strconv.ParseFloat(r["analysis_offered"], 64)
		if err == nil && errCores == nil && errOffered == nil {
			out = append(out, cpuSample{at: at.Unix(), cores: cores, offered: offered})
		}
	}
	return out
}

// knee is the first step past settling whose backlog of changes grew through it while changes waited
// longer: the load analysis did not keep up with.
func knee(rows []stepRow) *stepRow {
	for i := range rows {
		if rows[i].Step != "settle" && rows[i].Grew && rows[i].Longer {
			return &rows[i]
		}
	}
	return nil
}

// reportSteps reads each step of a run's load from Prometheus, says what each did, and names the knee.
func reportSteps(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("report steps", flag.ContinueOnError)
	fs.SetOutput(stderr)
	prom := fs.String("prom", "", "Prometheus that kept the run's series, such as http://127.0.0.1:9090 (required)")
	stepsPath := fs.String("steps", "", "the run's steps.csv (required)")
	samplesPath := fs.String("samples", "", "the run's samples.csv (required)")
	out := fs.String("out", "", "file to write each step's readings to as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *prom == "" {
		return errors.New("report steps: name Prometheus with --prom")
	}
	stepRows, err := readCSV(*stepsPath)
	if err != nil {
		return err
	}
	samples, err := readCSV(*samplesPath)
	if err != nil {
		return err
	}
	p := prometheus{url: strings.TrimSuffix(*prom, "/"), client: &http.Client{Timeout: requestLimit}}
	cpu := cpuSamples(samples)
	var rows []stepRow
	for _, r := range stepRows {
		accel, errAccel := strconv.ParseFloat(r["accel"], 64)
		start, errStart := strconv.ParseInt(r["start"], 10, 64)
		end, errEnd := strconv.ParseInt(r["end"], 10, 64)
		if err := errors.Join(errAccel, errStart, errEnd); err != nil {
			return fmt.Errorf("%s: step %q: %w", *stepsPath, r["step"], err)
		}
		row := measureStep(ctx, p, step{name: r["step"], accel: accel, start: start, end: end}, cpu)
		printStep(row, stdout)
		rows = append(rows, row)
	}
	k := knee(rows)
	printKnee(rows, k, stdout)
	if *out == "" {
		return nil
	}
	record := struct {
		Steps []stepRow `json:"steps"`
		Knee  *string   `json:"knee"`
	}{Steps: rows}
	if k != nil {
		record.Knee = &k.Step
	}
	body, err := json.MarshalIndent(record, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(*out, append(body, '\n'), 0o644)
}

// unread says a value Prometheus did not answer as unread, never as zero.
func unread(v *float64, unit string, digits int) string {
	if v == nil {
		return "unread"
	}
	return strconv.FormatFloat(*v, 'f', digits, 64) + unit
}

// seconds are measures read in seconds or in pods, said as numbers rather than as shares.
func seconds(name string) bool {
	return strings.Contains(name, "seconds") || strings.Contains(name, "waiting")
}

func printStep(r stepRow, out io.Writer) {
	minutes := strconv.FormatFloat(r.Minutes, 'f', -1, 64)
	if !strings.Contains(minutes, ".") {
		minutes += ".0"
	}
	fmt.Fprintf(out, "step %s at %sx for %s min: %s commits made, changes %s arriving and %s settling; backlog %s, %s, %s; "+
		"lag p95 %s then %s; oldest waiting %s; a change spent %s queued and %s running; from the commit: stale p95 %s, "+
		"caught up p95 %s; lost deliveries %s\n", r.Step, short(r.Accel), minutes, unread(r.Commits, "/s", 2),
		unread(r.Arriving, "/s", 2), unread(r.Settling, "/s", 2), unread(r.Backlog[0], "", 0), unread(r.Backlog[1], "", 0),
		unread(r.Backlog[2], "", 0), unread(r.LagP95[0], "s", 0), unread(r.LagP95[1], "s", 0), unread(r.Oldest[1], "s", 0),
		unread(r.InQueued, "s", 0), unread(r.InRunning, "s", 0), unread(r.TruthStaleP95, "s", 0),
		unread(r.TruthLagP95, "s", 0), unread(r.LostDeliveries, "", 0))
	use := slices.SortedFunc(slices.Values(r.Use), func(a, b measure) int { return strings.Compare(a.name, b.name) })
	var said []string
	for _, m := range use {
		if seconds(m.name) {
			said = append(said, m.name+" "+short(m.value))
		} else {
			said = append(said, m.name+" "+percent(m.value))
		}
	}
	fmt.Fprintln(out, "  use: "+cmp.Or(strings.Join(said, ", "), "unread"))
	said = nil
	for _, m := range r.MostTime {
		said = append(said, fmt.Sprintf("%s/%s %.0fs", m.pool, m.stage, m.seconds))
	}
	fmt.Fprintln(out, "  most time: "+cmp.Or(strings.Join(said, ", "), "unread"))
}

func printKnee(rows []stepRow, k *stepRow, out io.Writer) {
	switch {
	case len(rows) == 0:
		fmt.Fprintln(out, "no steps ran")
		return
	case k == nil:
		fmt.Fprintf(out, "no knee: analysis kept up with every step, up to %sx\n", short(rows[len(rows)-1].Accel))
		return
	}
	// A slot idle while work waits is lost to claiming, not a resource that is full, so it is said apart.
	var full, lost, shares []measure
	for _, m := range k.Use {
		switch {
		case strings.Contains(m.name, "left idle"):
			if m.full {
				lost = append(lost, m)
			}
		case m.full:
			full = append(full, m)
		}
		if !seconds(m.name) && !strings.Contains(m.name, "left idle") {
			shares = append(shares, m)
		}
	}
	fuller := func(a, b measure) int { return cmp.Compare(b.value, a.value) }
	slices.SortStableFunc(full, fuller)
	slices.SortStableFunc(shares, fuller)
	var named, mostUsed []string
	for _, m := range full {
		named = append(named, fmt.Sprintf("%s (%s)", m.name, short(m.value)))
	}
	for _, m := range shares[:min(3, len(shares))] {
		mostUsed = append(mostUsed, m.name+" "+percent(m.value))
	}
	line := fmt.Sprintf("knee: step %s at %sx, where changes arrived faster than they settled throughout and waits grew; "+
		"full: %s", k.Step, short(k.Accel), cmp.Or(strings.Join(named, ", "), "nothing measured"))
	if len(mostUsed) > 0 {
		line += "; most used: " + strings.Join(mostUsed, ", ")
	}
	for _, m := range lost {
		line += fmt.Sprintf("; %s: %s", m.name, percent(m.value))
	}
	if len(k.MostTime) > 0 {
		line += fmt.Sprintf("; most time in %s/%s", k.MostTime[0].pool, k.MostTime[0].stage)
	}
	fmt.Fprintln(out, line)
}
