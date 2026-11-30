package telemetry

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A worker's stages follow one another, so the CPU its container spent between one stage ending and
// the next ending is the next one's: a query server that outlives the stage it evaluated in is
// counted there, where a count of exited children would put it all at the end.
func TestEachStageKeepsTheCPUItsContainerSpentSinceTheOneBefore(t *testing.T) {
	readings := []float64{10, 13, 13.5, 20}
	tl := NewCPUTimeline(func() (float64, bool) {
		r := readings[0]
		readings = readings[1:]
		return r, true
	})
	at := time.Now()
	for _, stage := range []string{"checkout", "database", "evaluate"} {
		Stage(WithTimeline(context.Background(), tl), "discovery", stage, at, at.Add(time.Second))
	}

	want := map[string]float64{"checkout": 3, "database": 0.5, "evaluate": 6.5}
	for _, s := range tl.Stages() {
		if s.CPU == nil || *s.CPU != want[s.Stage] {
			t.Errorf("%s spent %v of CPU, want %v", s.Stage, s.CPU, want[s.Stage])
		}
	}
}

// A reading that fails leaves that stage's CPU unmeasured, and every stage after it: the next reading
// would hold two stages' CPU, and absent is not zero.
func TestAStageWhoseCPUCouldNotBeReadClaimsNone(t *testing.T) {
	readings := []struct {
		cpu float64
		ok  bool
	}{{1, true}, {2, true}, {0, false}, {9, true}}
	tl := NewCPUTimeline(func() (float64, bool) {
		r := readings[0]
		readings = readings[1:]
		return r.cpu, r.ok
	})
	at := time.Now()
	for _, stage := range []string{"checkout", "database", "evaluate"} {
		Stage(WithTimeline(context.Background(), tl), "discovery", stage, at, at.Add(time.Second))
	}

	stages := tl.Stages()
	if stages[0].CPU == nil || *stages[0].CPU != 1 {
		t.Errorf("checkout spent %v of CPU, want 1", stages[0].CPU)
	}
	for _, s := range stages[1:] {
		if s.CPU != nil {
			t.Errorf("%s claims %v of CPU after a reading failed", s.Stage, *s.CPU)
		}
	}
	plain := &Timeline{}
	Stage(WithTimeline(context.Background(), plain), "discovery", "checkout", at, at.Add(time.Second))
	if s := plain.Stages(); len(s) != 1 || s[0].CPU != nil {
		t.Errorf("a timeline that reads no CPU kept %+v", s)
	}
}

// Inside a container cgroup v2 names the container's own group, so its cpu.stat counts every process
// the worker ran, finished or not.
func TestTheContainersCPUIsReadFromItsCgroup(t *testing.T) {
	dir := t.TempDir()
	stat := filepath.Join(dir, "cpu.stat")
	if err := os.WriteFile(stat, []byte("usage_usec 2500000\nuser_usec 2000000\nsystem_usec 500000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := CgroupCPU(stat)(); !ok || got != 2.5 {
		t.Errorf("read %v (%v) from usage_usec 2500000, want 2.5 seconds", got, ok)
	}
	if _, ok := CgroupCPU(filepath.Join(dir, "absent"))(); ok {
		t.Error("a missing cpu.stat was read as a measurement")
	}
	if err := os.WriteFile(stat, []byte("usage_usec many\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := CgroupCPU(stat)(); ok {
		t.Error("a cpu.stat whose usage is not a number was read as a measurement")
	}
}
