package simgithub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/events"
	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/synthetic"
	"github.com/advanced-security/codeql-abom/internal/synthetic/synthetictest"
	"github.com/advanced-security/codeql-abom/internal/waittest"
)

// wallClock is a wall clock a test moves.
type wallClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *wallClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *wallClock) Add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = c.now.Add(d) }

func post(t *testing.T, url, body string) int {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// controls serves sim's controls, as a run reaches them, and answers where.
func controls(t *testing.T, sim *Server) string {
	t.Helper()
	srv := httptest.NewServer(sim.ControlHandler())
	t.Cleanup(srv.Close)
	return srv.URL
}

func simMetrics(t *testing.T, base string) string {
	t.Helper()
	resp, err := http.Get(base + "/_sim/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func identity(t *testing.T, base string) Identity {
	t.Helper()
	resp, err := http.Get(base + "/_sim/identity")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var id Identity
	if err := json.NewDecoder(resp.Body).Decode(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// Every pool's egress listener reaches the simulated GitHub, an authoring agent's among them, so the
// surface it reaches answers none of the run's controls: nothing a worker does may move the world's
// clock, write or read the freshness a run is judged by, read the deliveries on the relay, or read
// what the world holds. Those are served apart, where no listener goes.
func TestTheSurfaceAWorkerReachesAnswersNoneOfTheRunsControls(t *testing.T) {
	sim, srv, _ := simulated(t, 20)
	sim.Relay, sim.WebhookSecret = "channel", []byte("whsec")
	control := httptest.NewServer(sim.ControlHandler())
	defer control.Close()
	repo := sim.World.Repositories(sim.World.Orgs()[0])[0].FullName()
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/_sim/clock", `{"accel": 60}`},
		{http.MethodPost, "/_sim/freshness", `{"analyzed": {}}`},
		{http.MethodGet, "/relay/channel", ""},
		{http.MethodGet, "/_sim/metrics", ""},
		{http.MethodGet, "/_sim/truth?repo=" + repo, ""},
	} {
		req, err := http.NewRequest(c.method, srv.URL+c.path, strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s answered %d where a worker reaches the simulator", c.method, c.path, resp.StatusCode)
		}
	}
	if code := post(t, control.URL+"/_sim/clock", `{"accel": 60}`); code != http.StatusOK {
		t.Errorf("the controls answered setting the clock with %d", code)
	}
	if code := post(t, control.URL+"/_sim/freshness", `{"analyzed": {}}`); code != http.StatusOK {
		t.Errorf("the controls answered a freshness reading with %d", code)
	}
	if m := simMetrics(t, control.URL); !strings.Contains(m, "abom_sim_clock_acceleration") {
		t.Errorf("the controls serve no metrics:\n%s", m)
	}
}

// A run sets its load by how fast simulated time runs, and the schedule it ran is part of what a
// number was measured on: each rate runs on from where the clock stood, and the schedule is named
// beside the world.
func TestTheClockRunsAtTheRateLastSetFromWhereItStood(t *testing.T) {
	sim, _, _ := simulated(t, 20)
	wall := &wallClock{now: time.Unix(1_800_000_000, 0)}
	sim.Wall, sim.Started = wall.Now, wall.Now()
	anchor := sim.World.Profile.Anchor
	control := controls(t, sim)

	wall.Add(time.Hour)
	if got := sim.Now(); !got.Equal(anchor) {
		t.Fatalf("a held clock reads %v, want the anchor %v", got, anchor)
	}
	if code := post(t, control+"/_sim/clock", `{"accel": 60}`); code != http.StatusOK {
		t.Fatalf("setting the clock answered %d", code)
	}
	wall.Add(10 * time.Second)
	if got, want := sim.Now(), anchor.Add(10*time.Minute); !got.Equal(want) {
		t.Errorf("ten seconds at sixty a second reads %v, want %v", got, want)
	}
	post(t, control+"/_sim/clock", `{"accel": 0}`)
	wall.Add(time.Hour)
	if got, want := sim.Now(), anchor.Add(10*time.Minute); !got.Equal(want) {
		t.Errorf("held again an hour later the clock reads %v, want where it stood, %v", got, want)
	}

	if c := identity(t, control).Clock; len(c) != 3 || c[1].Accel != 60 || !c[1].Sim.Equal(anchor) ||
		c[2].Accel != 0 || !c[2].Sim.Equal(anchor.Add(10*time.Minute)) {
		t.Errorf("the schedule is %+v, want held, sixty a second from the anchor, then held ten minutes on", c)
	}
	for _, bad := range []string{`{}`, `{"accel": -1}`, `{"accel": 1e9}`} {
		if code := post(t, control+"/_sim/clock", bad); code != http.StatusBadRequest {
			t.Errorf("%s set the clock (%d)", bad, code)
		}
	}
}

// Two rates set at once are both kept, in the order they took effect: a rate lost from the schedule
// would have the clock read again from one that omits it, and run simulated time backwards.
func TestRatesSetAtOnceAreAllKeptInOrder(t *testing.T) {
	sim, _, _ := simulated(t, 20)
	start := time.Unix(1_800_000_000, 0)
	var reads atomic.Int32
	first, release := make(chan struct{}), make(chan struct{})
	sim.Started = start
	sim.Wall = func() time.Time {
		n := reads.Add(1)
		if n == 1 {
			// The first rate reads the wall clock and waits there while the second is set.
			close(first)
			<-release
		}
		return start.Add(time.Duration(n) * time.Minute)
	}
	var wg sync.WaitGroup
	wg.Go(func() { sim.SetAccel(60) })
	<-first
	wg.Go(func() { sim.SetAccel(120) })
	// Long enough for a second rate that does not wait for the first to be kept before it.
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()

	got := sim.schedule()
	if len(got) != 3 || got[1].Accel != 60 || got[2].Accel != 120 {
		t.Fatalf("two rates set at once left the schedule %+v; want held, then both in the order set", got)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Wall.Before(got[i-1].Wall) || got[i].Sim.Before(got[i-1].Sim) {
			t.Errorf("the schedule %+v runs backwards", got)
		}
	}
}

// A run on a store an earlier run left behind starts the world's clock where that run left it. Started at
// the anchor again, it would push commits the store already took, which ABOM drops as repeats, and
// ABOM would find every repository moved back to where it stood a run ago.
func TestTheClockStartsWhereItIsTold(t *testing.T) {
	sim, _, _ := simulated(t, 20)
	wall := &wallClock{now: time.Unix(1_800_000_000, 0)}
	sim.Wall, sim.Started = wall.Now, wall.Now()
	sim.StartAt = sim.World.Profile.Anchor.Add(72 * time.Hour)
	sim.SetAccel(60)

	if got := sim.Now(); !got.Equal(sim.StartAt) {
		t.Errorf("a clock told to start three days on reads %v, want %v", got, sim.StartAt)
	}
	wall.Add(10 * time.Second)
	if got, want := sim.Now(), sim.StartAt.Add(10*time.Minute); !got.Equal(want) {
		t.Errorf("ten seconds at sixty a second from the start reads %v, want %v", got, want)
	}
}

// Every commit the clock reaches during a run is delivered once, as GitHub delivers a push, on the
// channel a coordinator reads as it reads smee.io, and signed so ABOM's own relay and receiver take
// it: the change a stress run measures arrives the way a real one would.
func TestEveryCommitTheClockReachesArrivesOnceAsASignedPushABOMTakes(t *testing.T) {
	sim, _, _ := simulated(t, 30)
	wall := &wallClock{now: time.Unix(1_800_000_000, 0)}
	sim.Wall, sim.Started = wall.Now, wall.Now()
	sim.Relay, sim.WebhookSecret = "channel", []byte("whsec")
	control := controls(t, sim)

	type push struct{ repository, before, after string }
	var mu sync.Mutex
	got, deliveries := map[push]int{}, map[string]bool{}
	received := 0
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := events.Verify([]byte("whsec"), body, r.Header.Get("X-Hub-Signature-256")); err != nil ||
			r.Header.Get("X-GitHub-Event") != "push" {
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
		var p struct {
			Before, After string
			Repository    struct {
				FullName string `json:"full_name"`
			}
		}
		_ = json.Unmarshal(body, &p)
		mu.Lock()
		got[push{strings.ToLower(p.Repository.FullName), p.Before, p.After}]++
		deliveries[r.Header.Get("X-GitHub-Delivery")] = true
		received++
		mu.Unlock()
	}))
	defer receiver.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = (&ghapp.Relay{Source: control + "/relay/channel", Target: receiver.URL}).Run(ctx) }()
	waittest.Until(t, "the relay to read the channel", func() bool { return sim.relay.reading() > 0 })

	start := sim.Now()
	next := sim.queue()
	sim.SetAccel(maxAccel)
	wall.Add(5 * time.Minute)
	end := sim.Now()
	sim.step(next)
	want := map[push]int{}
	for _, org := range sim.World.Orgs() {
		for _, r := range sim.World.Repositories(org) {
			h := sim.cache.get(r)
			for i := 1; i < len(h.ids); i++ {
				if h.times[i].After(start) && !h.times[i].After(end) {
					want[push{strings.ToLower(r.FullName()), h.ids[i-1], h.ids[i]}]++
				}
			}
		}
	}
	if len(want) == 0 {
		t.Fatal("the world makes no commit in the month the clock moved through")
	}
	// Each commit was handed to the channel once, so once that many have arrived no other is coming.
	if m, line := simMetrics(t, control), fmt.Sprintf(`abom_sim_events_total{event="push",outcome="sent"} %d`, len(want)); !strings.Contains(m, line) {
		t.Fatalf("the simulator's metrics lack %q:\n%s", line, m)
	}
	waittest.Until(t, "every push to arrive", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return received >= len(want)
	})

	mu.Lock()
	defer mu.Unlock()
	for p, n := range want {
		if got[p] != n {
			t.Errorf("%s moving from %s to %s arrived %d times, want %d", p.repository, p.before, p.after, got[p], n)
		}
	}
	for p, n := range got {
		if want[p] == 0 {
			t.Errorf("%s moving from %s to %s arrived %d times, and the clock made no such commit in the run", p.repository, p.before, p.after, n)
		}
	}
	if len(deliveries) != received {
		t.Errorf("%d pushes arrived under %d deliveries, so ABOM would take some as repeats", received, len(deliveries))
	}
}

// A restarted simulator resends a commit under the delivery it first sent it as, so ABOM takes it
// once; and a delivery nobody reads, or that every reader is too far behind to take, is counted as
// lost rather than sent.
func TestACommitIsOneDeliveryHoweverOftenSentAndALostOneIsCounted(t *testing.T) {
	sim, _, _ := simulated(t, 30)
	sim.Relay, sim.WebhookSecret = "channel", []byte("whsec")
	busy := synthetictest.WithCommits(sim.World, 3)
	if len(busy) == 0 {
		t.Fatal("the world holds no repository with three commits")
	}
	repo := busy[0]
	delivery := func(data []byte) string {
		var d struct {
			ID string `json:"x-github-delivery"`
		}
		if err := json.Unmarshal(data, &d); err != nil || d.ID == "" {
			t.Fatalf("a delivery names no id: %s", data)
		}
		return d.ID
	}

	sim.pushed(repo, 1)
	stream := sim.relay.listen(2)
	sim.pushed(repo, 1)
	sim.pushed(repo, 2)
	sim.pushed(repo, 2)
	first, second := delivery(<-stream), delivery(<-stream)

	restarted := &Server{World: sim.World, Started: time.Now(), Cache: t.TempDir(), Key: sim.Key,
		Relay: "channel", WebhookSecret: []byte("whsec")}
	again := restarted.relay.listen(1)
	restarted.pushed(repo, 1)
	if resent := delivery(<-again); resent != first {
		t.Errorf("a restarted simulator sent the same commit as %s, after %s", resent, first)
	}
	if second == first {
		t.Errorf("two commits were both sent as %s", first)
	}
	m := simMetrics(t, controls(t, sim))
	for _, line := range []string{
		`abom_sim_events_total{event="push",outcome="unheard"} 1`,
		`abom_sim_events_total{event="push",outcome="sent"} 2`,
		`abom_sim_events_total{event="push",outcome="dropped"} 1`,
	} {
		if !strings.Contains(m, line) {
			t.Errorf("the simulator's metrics lack %q:\n%s", line, m)
		}
	}
}

// REST and GraphQL serve a head as the clock reaches it, which can be before the delivery loop records
// it: an analyzed commit the loop has not recorded yet still follows every one it has, so the repository
// is fresh and caught up with each of them.
func TestAnAnalyzedCommitNotYetRecordedIsCaughtUpWithEveryOneBefore(t *testing.T) {
	sim, _, _ := simulated(t, 40)
	wall := &wallClock{now: time.Unix(1_800_000_000, 0)}
	sim.Wall = wall.Now
	control := controls(t, sim)
	busy := synthetictest.WithCommits(sim.World, 4)
	if len(busy) == 0 {
		t.Fatal("the world holds no repository with four commits")
	}
	a := busy[0]
	sim.pushed(a, 1)
	wall.Add(time.Minute)
	sim.pushed(a, 2)
	wall.Add(time.Minute)
	body := fmt.Sprintf(`{"analyzed": {%q: %q}}`, a.FullName(), sim.cache.get(a).ids[3])
	if code := post(t, control+"/_sim/freshness", body); code != http.StatusOK {
		t.Fatalf("reading freshness answered %d", code)
	}
	m := simMetrics(t, control)
	for _, line := range []string{
		`abom_sim_changed_repositories{state="fresh"} 1`,
		`abom_sim_changed_repositories{state="stale"} 0`,
		// Both changes caught up, two minutes and one after landing.
		`abom_sim_change_lag_seconds_count 2`,
		`abom_sim_change_lag_seconds_sum 180`,
	} {
		if !strings.Contains(m, line+"\n") {
			t.Errorf("the simulator's metrics lack %q:\n%s", line, m)
		}
	}
}

// Freshness is read against the commits delivered during the run: a repository whose analyzed commit
// is the last delivered is fresh, one behind is stale from the first change it has not analyzed, one
// analyzed at none of them is stale from the first, and each change caught up with is timed once, from
// landing to the first reading that found it analyzed.
func TestFreshnessIsReadAgainstWhatWasDeliveredDuringTheRun(t *testing.T) {
	sim, _, _ := simulated(t, 40)
	wall := &wallClock{now: time.Unix(1_800_000_000, 0)}
	sim.Wall = wall.Now
	control := controls(t, sim)
	busy := synthetictest.WithCommits(sim.World, 4)
	if len(busy) < 4 {
		t.Fatal("the world holds no four repositories with four commits")
	}
	a, b, c, d := busy[0], busy[1], busy[2], busy[3]
	sim.pushed(a, 1)
	sim.pushed(b, 1)
	sim.pushed(d, 1)
	wall.Add(time.Minute)
	sim.pushed(a, 2)
	sim.pushed(b, 2)
	wall.Add(time.Minute)
	sim.pushed(b, 3)
	sim.pushed(c, 1)
	wall.Add(time.Minute)
	id := func(r *synthetic.Repo, i int) string { return sim.cache.get(r).ids[i] }
	read := func(analyzed map[*synthetic.Repo]string) string {
		body := map[string]map[string]string{"analyzed": {}}
		for r, sha := range analyzed {
			body["analyzed"][r.FullName()] = sha
		}
		raw, _ := json.Marshal(body)
		if code := post(t, control+"/_sim/freshness", string(raw)); code != http.StatusOK {
			t.Fatalf("reading freshness answered %d", code)
		}
		return simMetrics(t, control)
	}
	expect := func(m string, lines ...string) {
		t.Helper()
		for _, line := range lines {
			if !strings.Contains(m, line+"\n") {
				t.Errorf("the simulator's metrics lack %q:\n%s", line, m)
			}
		}
	}

	m := read(map[*synthetic.Repo]string{a: id(a, 2), b: id(b, 1), c: id(c, 0)})
	expect(m,
		`abom_sim_changed_repositories{state="fresh"} 1`,
		`abom_sim_changed_repositories{state="stale"} 2`,
		`abom_sim_changed_repositories{state="unanalyzed"} 1`,
		// b has waited two minutes since its second change landed, c one since its first.
		`abom_sim_staleness_seconds{quantile="1"} 120`,
		// Caught up: a's two changes, three minutes and two after landing, and b's first, three.
		`abom_sim_change_lag_seconds_count 3`,
		`abom_sim_change_lag_seconds_sum 480`,
		`abom_sim_change_lag_seconds_bucket{le="120"} 1`,
		`abom_sim_change_lag_seconds_bucket{le="300"} 3`,
	)
	if !strings.Contains(m, `abom_sim_commits_total{kind=`) {
		t.Errorf("the simulator counts no commit by kind:\n%s", m)
	}

	wall.Add(time.Minute)
	m = read(map[*synthetic.Repo]string{a: id(a, 2), b: id(b, 3), c: id(c, 0)})
	expect(m,
		`abom_sim_changed_repositories{state="fresh"} 2`,
		`abom_sim_changed_repositories{state="stale"} 1`,
		// b's second and third changes, three minutes and two after landing; a's are not timed again.
		`abom_sim_change_lag_seconds_count 5`,
		`abom_sim_change_lag_seconds_sum 780`,
	)
}

// GitHub does not deliver every webhook, nor at once, and only the poll and the sweep would notice a
// push whose delivery never came: a run may lose a share of deliveries and hold the rest back, each
// delivery's fate drawn from its id, so a repeat of the run on the same world loses the same ones. The
// share is named beside the world, as a number measured on it depends on it.
func TestARunCanLoseAShareOfDeliveriesTheSameWayEachTime(t *testing.T) {
	sim, _, _ := simulated(t, 200)
	sim.Relay, sim.WebhookSecret = "channel", []byte("whsec")
	sim.Deliveries = Deliveries{Lost: 0.3}
	busy := synthetictest.WithCommits(sim.World, 2)
	if len(busy) < 50 {
		t.Fatalf("only %d repositories have a commit to push", len(busy))
	}
	sent := func(s *Server) map[string]bool {
		stream := s.relay.listen(1000)
		for _, r := range busy {
			s.pushed(r, 1)
		}
		ids := map[string]bool{}
		for len(stream) > 0 {
			var d struct {
				ID string `json:"x-github-delivery"`
			}
			if err := json.Unmarshal(<-stream, &d); err != nil {
				t.Fatal(err)
			}
			ids[d.ID] = true
		}
		return ids
	}

	first := sent(sim)
	again := &Server{World: sim.World, Started: time.Now(), Cache: t.TempDir(), Key: sim.Key,
		Relay: "channel", WebhookSecret: []byte("whsec"), Deliveries: Deliveries{Lost: 0.3}}
	second := sent(again)

	if len(first) == 0 || len(first) >= 150 {
		t.Errorf("%d deliveries of about 150 arrived with 30%% lost; want some lost and some sent", len(first))
	}
	if !maps.Equal(first, second) {
		t.Errorf("the same run lost different deliveries the second time: %d then %d arrived", len(first), len(second))
	}
	control := controls(t, sim)
	m := simMetrics(t, control)
	if !strings.Contains(m, `abom_sim_events_total{event="push",outcome="lost"} `) {
		t.Errorf("the simulator's metrics do not count the lost deliveries:\n%s", m)
	}
	if lost := identity(t, control).Deliveries.Lost; lost != 0.3 {
		t.Errorf("the identity names %v of deliveries lost, want 0.3", lost)
	}
}

// A delivery held back is sent when its wait is over and not before, each wait drawn from its delivery's
// id and spread over no more than the run allows.
func TestADelayedDeliveryIsSentOnlyWhenItsWaitIsOver(t *testing.T) {
	sim, _, _ := simulated(t, 30)
	sim.Relay, sim.WebhookSecret = "channel", []byte("whsec")
	sim.Deliveries = Deliveries{DelayedUpTo: time.Minute}
	var waits []time.Duration
	var sends []func()
	sim.after = func(d time.Duration, f func()) { waits, sends = append(waits, d), append(sends, f) }
	stream := sim.relay.listen(100)
	for _, r := range synthetictest.WithCommits(sim.World, 2) {
		sim.pushed(r, 1)
	}

	if len(sends) < 10 {
		t.Fatalf("%d deliveries were held back; want every one the world's pushes made", len(sends))
	}
	if len(stream) != 0 {
		t.Fatalf("%d deliveries held back were sent at once", len(stream))
	}
	for _, d := range waits {
		if d <= 0 || d > time.Minute {
			t.Errorf("a delivery was held back %v; want some of the minute allowed", d)
		}
	}
	if longest := slices.Max(waits); longest < 30*time.Second {
		t.Errorf("the longest of %d waits is %v; want them spread over the minute allowed", len(waits), longest)
	}
	sends[0]()
	if len(stream) != 1 {
		t.Errorf("%d deliveries arrived once one wait was over; want 1", len(stream))
	}
	want := fmt.Sprintf(`abom_sim_events_delayed_total{event="push"} %d`, len(sends))
	if m := simMetrics(t, controls(t, sim)); !strings.Contains(m, want) {
		t.Errorf("the simulator's metrics do not count the deliveries held back as %s:\n%s", want, m)
	}
}
