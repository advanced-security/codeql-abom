package main

import (
	"bytes"
	"context"
	"encoding/pem"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/simgithub"
	"github.com/advanced-security/codeql-abom/internal/synthetic/synthetictest"
)

// controls serves a simulator's controls over TLS, as a run reaches them, and answers where and the
// CA file that trusts them.
func controls(t *testing.T, sim *simgithub.Server) (string, string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(sim.ControlHandler())
	// A client refusing the certificate is a case below, not news.
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return srv.URL, ca
}

// A run sets the world's clock, keeps where it stood as world@time when it ends, and the next run
// resumes from there: what the next serve is told is exactly what the last one's clock said, and
// nothing else is carried into its manifest.
func TestAClockKeptByOneRunIsWhereTheNextResumes(t *testing.T) {
	w := synthetictest.World(t, 1, 20)
	sim := &simgithub.Server{World: w, Started: time.Now(), Cache: t.TempDir()}
	url, ca := controls(t, sim)
	kept := filepath.Join(t.TempDir(), "clock")
	clock := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(context.Background(), append([]string{"clock"}, args...), &out, &bytes.Buffer{})
		return strings.TrimSpace(out.String()), err
	}

	if _, err := clock("--sim", url, "--ca", ca, "--accel", "600", "--save", kept); err != nil {
		t.Fatal(err)
	}
	if segments := sim.SetAccel(0); len(segments) != 3 || segments[1].Accel != 600 {
		t.Errorf("the clock ran %+v, want held, then 600 a second", segments)
	}
	resumed, err := clock("--resume", kept)
	if err != nil {
		t.Fatal(err)
	}
	if world, at, err := parseStart(resumed); err != nil || world != w.ID || at.Before(w.Profile.Anchor) {
		t.Errorf("the next run resumes from %q (%v), want world %s at or after its anchor", resumed, err, w.ID)
	}
	if _, err := startAt(resumed, w); err != nil {
		t.Errorf("serve refuses the clock clock kept: %v", err)
	}

	if got, err := clock("--resume", filepath.Join(t.TempDir(), "none")); err != nil || got != "" {
		t.Errorf("a run with no clock kept resumes from %q (%v), want the anchor", got, err)
	}
	if err := os.WriteFile(kept, []byte("w-1\nkind: Secret@2026-01-01T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := clock("--resume", kept); err == nil || got != "" {
		t.Errorf("a kept clock that is not world@time resumed as %q", got)
	}
	if _, err := clock("--sim", url, "--accel", "1"); err == nil {
		t.Error("the clock was set over TLS nothing said to trust")
	}
}
