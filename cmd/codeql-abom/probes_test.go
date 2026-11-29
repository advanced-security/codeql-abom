package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/serve"
)

// listen is a loopback listener on a port of its own, kept open for whatever serves on it.
func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func answers(l net.Listener, path string, header ...string) int {
	r, err := http.NewRequest(http.MethodGet, "http://"+l.Addr().String()+path, nil)
	if err != nil {
		return 0
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// The probe listener stops with the interface's, since a kubelet restarts a server it cannot probe.
func TestTheProbeListenerServesBesideTheInterfaceAndStopsWithIt(t *testing.T) {
	web, probes := listen(t), listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveOn(ctx, &serve.Server{}, web, probes, io.Discard) }()

	if answers(probes, "/healthz") != http.StatusOK || answers(web, "/healthz") != http.StatusOK {
		t.Fatal("neither listener answers its health")
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("stopping returned %v", err)
	}
	if code := answers(probes, "/healthz"); code != 0 {
		t.Errorf("the probe port still answers %d after the server stopped", code)
	}
}

// A probe address already taken fails the start, since a server nobody can probe is killed anyway.
func TestAProbeAddressInUseStopsTheServer(t *testing.T) {
	taken := listen(t)
	cfg := serveConfig{addr: "127.0.0.1:0", probeAddr: taken.Addr().String()}
	if err := serveWithProbes(context.Background(), cfg, &serve.Server{}, io.Discard); err == nil {
		t.Error("a probe address in use returned no error")
	}
}

// Both listeners face a network in a cluster, so neither takes headers larger than any request needs.
func TestNeitherListenerTakesHeadersLargerThanAnyRequestNeeds(t *testing.T) {
	web, probes := listen(t), listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = serveOn(ctx, &serve.Server{}, web, probes, io.Discard) }()
	large := strings.Repeat("x", 256<<10)
	for name, l := range map[string]net.Listener{"interface": web, "probe": probes} {
		if code := answers(l, "/healthz", "X-Large", large); code != http.StatusRequestHeaderFieldsTooLarge {
			t.Errorf("the %s listener answered %d to 256 KiB of headers", name, code)
		}
	}
}

// A connection that never finishes its headers, or sits idle, is closed rather than held for good.
func TestAListenerBoundsHowLongAConnectionIsHeld(t *testing.T) {
	l := listener(nil)
	if l.ReadHeaderTimeout <= 0 || l.IdleTimeout <= 0 {
		t.Errorf("a listener holds a connection without bound: headers %s, idle %s", l.ReadHeaderTimeout, l.IdleTimeout)
	}
}
