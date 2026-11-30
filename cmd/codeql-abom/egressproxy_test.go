package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/egress"
)

// The listener reaches what it is told and nothing implied: Copilot's hosts unless others are named,
// and a private destination only as a host and a port exactly, which it says it reaches, since that
// is the one way a listener reaches inside the cluster.
func TestTheEgressProxyReachesWhatItIsToldAndSaysSo(t *testing.T) {
	for _, c := range []struct {
		args           []string
		refused        string
		allow, private []string
		said           string
	}{
		{allow: egress.CopilotHosts},
		{args: []string{"--allow", "github.com, .s3.amazonaws.com,"}, allow: []string{"github.com", ".s3.amazonaws.com"}},
		{args: []string{"--private", "abom-sim.abom-sim.svc:443"}, allow: egress.CopilotHosts,
			private: []string{"abom-sim.abom-sim.svc:443"}, said: "and abom-sim.abom-sim.svc:443 at a private address"},
		{args: []string{"--allow", " , "}, refused: "at least one host"},
		{args: []string{"--private", "abom-sim.abom-sim.svc"}, refused: "host:port destinations"},
		{args: []string{"--private", ":443"}, refused: "host:port destinations"},
		{args: []string{"--private", "abom-sim.abom-sim.svc:"}, refused: "host:port destinations"},
		{args: []string{"--private", "abom-sim:https"}, refused: "host:port destinations"},
		{args: []string{"stray"}, refused: "no arguments"},
	} {
		l, err := parseEgressProxy(c.args, io.Discard)
		switch {
		case c.refused != "":
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%v answered %v; want it refused naming %q", c.args, err, c.refused)
			}
		case err != nil:
			t.Errorf("%v: %v", c.args, err)
		case !slices.Equal(l.proxy.Allow, c.allow) || !slices.Equal(l.proxy.Private, c.private) ||
			!strings.Contains(l.said(), c.said):
			t.Errorf("%v reaches %v and privately %v, saying %q", c.args, l.proxy.Allow, l.proxy.Private, l.said())
		}
	}
}

// A listener serves what it did on a port of its own, beside the one its pool tunnels through, so a
// scraper reaches it without being a client the proxy admits.
func TestTheEgressProxyServesItsMetricsOnAPortOfItsOwn(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveEgressMetrics(ctx, l) }()
	for path, want := range map[string]string{"/metrics": "abom_egress_tunnels_open", "/healthz": "ok"} {
		resp, err := http.Get("http://" + l.Addr().String() + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), want) {
			t.Errorf("%s answered %d %q; want %q", path, resp.StatusCode, body, want)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("the metrics listener stopped with %v", err)
	}
}
