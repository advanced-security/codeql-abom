package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/simgithub"
	"github.com/advanced-security/codeql-abom/internal/synthetic/synthetictest"
)

// Where a run starts the world's clock names the world it was read from, so a store emptied for a new
// world starts at that world's anchor, and a time before the anchor is refused: what was made before it
// is the world's history, not commits a run delivers.
func TestTheStartNamesItsWorld(t *testing.T) {
	w := synthetictest.World(t, 1, 20)
	later := w.Profile.Anchor.Add(36 * time.Hour)
	for _, c := range []struct {
		spec, refused string
		want          time.Time
	}{
		{spec: w.ID + "@" + later.Format(time.RFC3339), want: later},
		{spec: "w-000000000000@" + later.Format(time.RFC3339)},
		{spec: w.ID + "@" + w.Profile.Anchor.Add(-time.Hour).Format(time.RFC3339), refused: "before"},
		{spec: w.ID + "@yesterday", refused: "RFC 3339"},
		{spec: later.Format(time.RFC3339), refused: "world@time"},
		{spec: "w-0; rm -rf /@" + later.Format(time.RFC3339), refused: "world@time"},
	} {
		got, err := startAt(c.spec, w)
		if c.refused != "" {
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%q: started at %v (%v), want it refused for %q", c.spec, got, err, c.refused)
			}
			continue
		}
		if err != nil || !got.Equal(c.want) {
			t.Errorf("%q: started at %v (%v), want %v", c.spec, got, err, c.want)
		}
	}
}

// serveFlags are what every serve below is given besides its case's own.
func serveFlags(data string, extra ...string) []string {
	return append([]string{"--data", data, "--repos", "20", "--pool", synthetictest.Corpus(), "--addr", "127.0.0.1:18443"},
		extra...)
}

// A relay publishes deliveries ABOM verifies, so serve refuses to publish one it cannot sign with the
// App's webhook secret rather than send a run's every change to be refused, refuses to lose or hold
// back deliveries it would not publish or by a share no run has, and keeps its controls off the
// address every egress listener reaches.
func TestServeRefusesWhatItCouldNotServeAsTold(t *testing.T) {
	unsigned, signed := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(signed, "webhook-secret"), []byte("whsec"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		data    string
		flags   []string
		refused string
	}{
		{unsigned, []string{"--relay-channel", "stress"}, "webhook-secret"},
		{signed, []string{"--relay-channel", "stress", "--deliveries-lost", "1.5"}, "--deliveries-"},
		{signed, []string{"--relay-channel", "stress", "--deliveries-lost", "-0.1"}, "--deliveries-"},
		{signed, []string{"--relay-channel", "stress", "--deliveries-delayed-up-to", "-1s"}, "--deliveries-"},
		{signed, []string{"--deliveries-lost", "0.5"}, "--deliveries-"},
		{signed, []string{"--deliveries-delayed-up-to", "1m"}, "--deliveries-"},
		{signed, []string{"--control-addr", "127.0.0.1:18443"}, "--control-addr"},
		{signed, []string{"--limits", "generous"}, "--limits"},
	} {
		if _, err := parseServe(serveFlags(c.data, c.flags...), &bytes.Buffer{}); err == nil ||
			!strings.Contains(err.Error(), c.refused) {
			t.Errorf("serve took %v: %v", c.flags, err)
		}
	}
}

// A run loses and holds back deliveries as serve was told to, on the channel it names.
func TestServeLosesAndHoldsBackTheDeliveriesItIsToldTo(t *testing.T) {
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "webhook-secret"), []byte("whsec"), 0o600); err != nil {
		t.Fatal(err)
	}
	sv, err := parseServe(serveFlags(data, "--relay-channel", "stress", "--deliveries-lost", "0.25",
		"--deliveries-delayed-up-to", "90s", "--limits", "off"), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	want := simgithub.Deliveries{Lost: 0.25, DelayedUpTo: 90 * time.Second}
	if sv.sim.Relay != "stress" || sv.sim.Deliveries != want || string(sv.sim.WebhookSecret) != "whsec" || !sv.sim.Limits.Off {
		t.Errorf("serve told to lose a quarter and hold back up to 90s on stress serves %q, %+v, limits off %v",
			sv.sim.Relay, sv.sim.Deliveries, sv.sim.Limits.Off)
	}
}
