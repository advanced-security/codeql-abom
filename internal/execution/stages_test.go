package execution

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/advanced-security/codeql-abom/internal/telemetry/telemetrytest"
)

// Where an attempt's time went is measured on both sides: the coordinator times granting, launching,
// waiting and verifying, and the worker times its own stages and signs them into its result. A worker
// reads what a repository wrote, so it may name only stages the coordinator knows: a name it made up
// is dropped rather than becoming a series.
func TestAnAttemptsStagesAreMeasuredAndAWorkerCannotNameOne(t *testing.T) {
	f := newFixture(t, func(ctx context.Context, task expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
		began := time.Now().Add(-5 * time.Second)
		telemetry.Stage(ctx, "analysis", "checkout", began, began.Add(3*time.Second))
		telemetry.Stage(ctx, "analysis", "../../a series of its own", began, began.Add(time.Second))
		telemetry.Stage(ctx, "analysis", "evaluate", began.Add(-240*time.Hour), began)
		return analysis(ctx, task, dir)
	})
	before := map[string]float64{}
	stages := []string{"grant", "launch", "verify", "fetch", "receipt", "checkout", "upload"}
	for _, stage := range stages {
		before[stage], _ = gathered(t, "abom_stage_seconds", "pool", "discovery", "stage", stage)
	}
	_, checkedOut := observedStage(t, "discovery", "checkout")
	evaluated, _ := observedStage(t, "discovery", "evaluate")

	if _, err := f.runner.Run(context.Background(), task(), t.TempDir()); err != nil {
		t.Fatal(err)
	}

	for _, stage := range stages {
		if got, _ := gathered(t, "abom_stage_seconds", "pool", "discovery", "stage", stage); got-before[stage] != 1 {
			t.Errorf("the %s stage was measured %v times, want once", stage, got-before[stage])
		}
	}
	if _, sum := observedStage(t, "discovery", "checkout"); sum-checkedOut != 3 {
		t.Errorf("the worker's checkout took %vs as the coordinator kept it, want the 3s the worker signed", sum-checkedOut)
	}
	if n, _ := observedStage(t, "discovery", "evaluate"); n != evaluated {
		t.Error("a stage longer than any attempt may run was kept")
	}
	// The worker here shares the coordinator's process; in a cluster nothing scrapes a worker, so what
	// matters is whether the coordinator took the name up under its pool.
	if _, ok := gathered(t, "abom_stage_seconds", "pool", "discovery", "stage", "../../a series of its own"); ok {
		t.Error("a stage the worker named itself became a series of the coordinator's")
	}
}

// An attempt's time is split into stages none of which holds another. The worker reports its own, so a
// coordinator stage around them would count the same seconds twice wherever stages are summed: in the
// share of a pool's time, and in choosing the stage that held the most lag.
func TestNoStageOfAnAttemptHoldsAnother(t *testing.T) {
	f := newFixture(t, func(ctx context.Context, task expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
		began := time.Now()
		time.Sleep(20 * time.Millisecond)
		telemetry.Stage(ctx, "analysis", "checkout", began, time.Now())
		return analysis(ctx, task, dir)
	})
	tl := &telemetry.Timeline{}
	if _, err := f.runner.Run(telemetry.WithTimeline(context.Background(), tl), task(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	stages := tl.Stages()
	if !slices.ContainsFunc(stages, func(s telemetry.StageTime) bool { return s.Stage == "checkout" }) {
		t.Fatalf("the worker's checkout is not among the attempt's stages: %+v", stages)
	}
	for i, a := range stages {
		for j, b := range stages {
			if i != j && !b.Start.Before(a.Start) && !a.End.Before(b.End) && a.End.Sub(a.Start) > b.End.Sub(b.Start) {
				t.Errorf("%s (%v to %v) holds %s (%v to %v)", a.Stage, a.Start, a.End, b.Stage, b.Start, b.End)
			}
		}
	}
}

// failingWait is a launcher whose worker runs and whose pod is then said to have failed.
type failingWait struct{ Launcher }

func (f failingWait) Wait(ctx context.Context, attempt string) error {
	if err := f.Launcher.Wait(ctx, attempt); err != nil {
		return err
	}
	return errors.New("the pod failed")
}

// A failed attempt reports no stages of its own, so the time it held its slot is one stage, rather than
// missing from where the pool's time went.
func TestAFailedAttemptsTimeIsAStageOfItsOwn(t *testing.T) {
	f := newFixture(t, analysis)
	f.runner.Launch = failingWait{f.launch}
	before, _ := observedStage(t, "discovery", "failed")

	if _, err := f.runner.Run(context.Background(), task(), t.TempDir()); err == nil {
		t.Fatal("an attempt whose pod failed succeeded")
	}

	if n, _ := observedStage(t, "discovery", "failed"); n-before != 1 {
		t.Errorf("a failed attempt's time was kept as %v stages, want one", n-before)
	}
}

func observedStage(t *testing.T, pool, stage string) (float64, float64) {
	s := telemetrytest.Read(t, "abom_stage_seconds", "pool", pool, "stage", stage)
	return s.Value, s.Sum
}

// What a pool's coordinator moves through the object store is counted by direction: a pack it hands
// over and a grant it keeps are put, and what it verifies and fetches is read back.
func TestWhatTheCoordinatorMovesThroughTheObjectStoreIsCounted(t *testing.T) {
	f := newFixture(t, analysis)
	put, _ := gathered(t, "abom_object_bytes_total", "pool", "discovery", "direction", "put")
	got, _ := gathered(t, "abom_object_bytes_total", "pool", "discovery", "direction", "get")

	if _, err := f.runner.Run(context.Background(), task(), t.TempDir()); err != nil {
		t.Fatal(err)
	}

	if now, _ := gathered(t, "abom_object_bytes_total", "pool", "discovery", "direction", "put"); now <= put {
		t.Errorf("put %v bytes, want the grant at least", now-put)
	}
	// edges.json and deps.json alone are 24 bytes; the attestation and the grant read back are more.
	if now, _ := gathered(t, "abom_object_bytes_total", "pool", "discovery", "direction", "get"); now-got < 24 {
		t.Errorf("read %v bytes, want at least the outputs fetched", now-got)
	}
}

// A worker signs the CPU its container spent in each stage beside the stage's time, and the
// coordinator keeps it under the pool: half an analysis's wall time can be waiting for a core, so only
// its CPU says which stage to make cheaper.
func TestAWorkerSignsTheCPUEachStageSpentAndTheCoordinatorKeepsIt(t *testing.T) {
	var f *fixture
	f = newFixture(t, func(ctx context.Context, task expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
		began := time.Now().Add(-5 * time.Second)
		f.spends(t, 4, 1<<30)
		telemetry.Stage(ctx, "analysis", "checkout", began, began.Add(time.Second))
		f.spends(t, 10, 1<<30)
		telemetry.Stage(ctx, "analysis", "evaluate", began.Add(time.Second), began.Add(3*time.Second))
		return analysis(ctx, task, dir)
	})
	f.spends(t, 0, 0)
	before := map[string]float64{}
	for _, stage := range []string{"checkout", "evaluate"} {
		before[stage] = stageCPU(t, "discovery", stage)
	}

	if _, err := f.runner.Run(context.Background(), task(), t.TempDir()); err != nil {
		t.Fatal(err)
	}

	for stage, want := range map[string]float64{"checkout": 4, "evaluate": 6} {
		if got := stageCPU(t, "discovery", stage) - before[stage]; got != want {
			t.Errorf("the %s stage spent %v of CPU as the coordinator kept it, want the %v the worker signed", stage, got, want)
		}
	}
}

// A worker reads what a repository wrote, so the CPU it signs is checked as its time is: a negative,
// infinite or impossible amount is dropped rather than skewing what every stage is compared by.
func TestCPUNoStageCouldHaveSpentIsDropped(t *testing.T) {
	f := newFixture(t, analysis)
	cpu := func(v float64) *float64 { return &v }
	before := stageCPU(t, "discovery", "evaluate")

	f.runner.workerStages(context.Background(), []Timing{
		{Stage: "evaluate", Started: time.Now(), Seconds: 2, CPUSeconds: cpu(-1)},
		{Stage: "evaluate", Started: time.Now(), Seconds: 2, CPUSeconds: cpu(math.Inf(1))},
		{Stage: "evaluate", Started: time.Now(), Seconds: 2, CPUSeconds: cpu(math.NaN())},
		{Stage: "evaluate", Started: time.Now(), Seconds: 2, CPUSeconds: cpu(1e9)},
		{Stage: "evaluate", Started: time.Now(), Seconds: 2},
	})

	if got := stageCPU(t, "discovery", "evaluate"); got != before {
		t.Errorf("CPU no stage could have spent was kept: %v more", got-before)
	}
}

func stageCPU(t *testing.T, pool, stage string) float64 {
	return telemetrytest.Read(t, "abom_stage_cpu_seconds", "pool", pool, "stage", stage).Sum
}
