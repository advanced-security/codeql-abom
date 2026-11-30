package egress

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/telemetry/telemetrytest"
	"github.com/advanced-security/codeql-abom/internal/waittest"
)

func gathered(t *testing.T, name string, labels ...string) float64 {
	return telemetrytest.Read(t, name, labels...).Value
}

// A pool's listener says what it admitted and refused, how long reaching a destination took and how
// much it carried, so a crawl held back at the proxy shows there rather than as slow analyses.
func TestTheProxyCountsWhatItAdmitsRefusesAndCarries(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	defer target.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(target.URL, "https://"))
	// Reached at the target's own listener: "localhost" may resolve to ::1 first, where another
	// process can hold the same port, and a tunnel to it says nothing about this one.
	listener := target.Listener.Addr().String()
	proxy := egressProxy(t, &Proxy{Allow: []string{"localhost"}, port: port,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, listener)
		}})
	client := &http.Client{Transport: &http.Transport{
		Proxy:             http.ProxyURL(proxy),
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // the test server's own certificate
	}}
	admitted, denied := gathered(t, "abom_egress_connects_total", "outcome", "admitted"),
		gathered(t, "abom_egress_connects_total", "outcome", "denied")
	dialed := gathered(t, "abom_egress_dial_seconds")
	down := gathered(t, "abom_egress_bytes_total", "direction", "down")
	// The gauge is the process's: a tunnel another test left open is still counted.
	before := gathered(t, "abom_egress_tunnels_open")

	resp, err := client.Get("https://localhost:" + port + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || len(body) != 4096 {
		t.Fatalf("read %d bytes through the tunnel, %v; want the target's 4096", len(body), err)
	}
	if refused, err := client.Get("https://127.0.0.1:" + port + "/"); err == nil {
		refused.Body.Close()
	}
	client.CloseIdleConnections()

	if got := gathered(t, "abom_egress_connects_total", "outcome", "admitted"); got-admitted != 1 {
		t.Errorf("admitted %v tunnels, want 1", got-admitted)
	}
	if got := gathered(t, "abom_egress_connects_total", "outcome", "denied"); got-denied != 1 {
		t.Errorf("denied %v tunnels, want 1", got-denied)
	}
	if got := gathered(t, "abom_egress_dial_seconds"); got-dialed != 1 {
		t.Errorf("timed %v dials, want 1", got-dialed)
	}
	var open, carried float64
	defer func() {
		if t.Failed() {
			t.Logf("last read: %v tunnels open beside %v before, %v bytes carried down", open, before, carried)
		}
	}()
	waittest.Until(t, "the tunnel to close having carried the 4096-byte body down", func() bool {
		open, carried = gathered(t, "abom_egress_tunnels_open"), gathered(t, "abom_egress_bytes_total", "direction", "down")-down
		return open <= before && carried >= 4096
	})
}
