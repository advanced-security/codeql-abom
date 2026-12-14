package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/egress"
	"github.com/advanced-security/codeql-abom/internal/spiffetest"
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
	go func() { done <- serveEgressMetrics(ctx, l, nil, metricsIdle) }()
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

// The metrics port closes a connection left idle, whoever left it: a client that never closes what it
// opened, as the coordinator once did on every read of the authorities, cannot leave the listener
// holding connections until it runs out of memory.
func TestTheEgressProxysMetricsPortClosesWhatIsLeftIdle(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = serveEgressMetrics(ctx, l, nil, 50*time.Millisecond) }()
	left := make([]*bufio.Reader, 8)
	for i := range left {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := io.WriteString(c, "GET /healthz HTTP/1.1\r\nHost: listener\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		left[i] = bufio.NewReader(c)
		resp, err := http.ReadResponse(left[i], nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for i, r := range left {
		if _, err := io.Copy(io.Discard, r); err != nil {
			t.Errorf("connection %d of %d, left idle, was still open five seconds later: %v", i+1, len(left), err)
		}
	}
}

// The authoring listener reads the hosts it is told to, forwarding only GET and HEAD under the paths
// named for each, and says so. A host both tunneled and read is refused, as is reading one with no
// identity to sign its authorities with or nowhere to publish them, and a path that is the whole host.
func TestTheEgressProxyReadsOnlyWhatItIsToldToAndSaysSo(t *testing.T) {
	identity := []string{"--identity-dir", "/var/run/secrets/spiffe.io", "--metrics-addr", ":4128"}
	reads := func(args ...string) []string { return append(args, identity...) }
	copilot := map[string][]string{"api.github.com": {"/copilot_internal/"}}
	for _, c := range []struct {
		args    []string
		refused string
		inspect map[string][]string
		said    string
	}{
		{args: reads("--inspect", "api.github.com=/copilot_internal/"), inspect: copilot,
			said: "reads api.github.com, forwarding only GET and HEAD under /copilot_internal/, and publishes the " +
				"authorities it signs them with on :4128, signed as the identity in /var/run/secrets/spiffe.io"},
		{args: reads("--inspect", "API.example.com=/a/, /b/", "--inspect", "api.github.com=/copilot_internal/"),
			inspect: map[string][]string{"api.example.com": {"/a/", "/b/"}, "api.github.com": {"/copilot_internal/"}},
			said:    "reads api.example.com, forwarding only GET and HEAD under /a/ and /b/, and api.github.com"},
		{args: nil, said: "on port 443, at public addresses"},
		{args: reads("--allow", "api.github.com", "--inspect", "api.github.com=/copilot_internal/"), refused: "both tunneled to and read"},
		{args: reads("--allow", ".GitHub.com", "--inspect", "api.github.com=/copilot_internal/"), refused: "both tunneled to and read"},
		{args: []string{"--inspect", "api.github.com=/copilot_internal/", "--metrics-addr", ":4128"}, refused: "--identity-dir"},
		{args: []string{"--inspect", "api.github.com=/copilot_internal/", "--identity-dir", "/x"}, refused: "--metrics-addr"},
		{args: reads("--inspect", "api.github.com"), refused: "host=/path"},
		{args: reads("--inspect", "api.github.com="), refused: "host=/path"},
		{args: reads("--inspect", "api.github.com=copilot_internal/"), refused: "a clean path"},
		{args: reads("--inspect", "api.github.com=/copilot_internal/../"), refused: "a clean path"},
		{args: reads("--inspect", "api.github.com=/"), refused: "the whole host"},
		{args: reads("--inspect", ".github.com=/x/"), refused: "a host's name"},
		{args: reads("--inspect", "api.github.com:443=/x/"), refused: "a host's name"},
		{args: reads("--inspect", "api.github.com=/x/", "--inspect", "API.github.com=/y/"), refused: "twice"},
	} {
		l, err := parseEgressProxy(c.args, io.Discard)
		switch {
		case c.refused != "":
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%v answered %v; want it refused naming %q", c.args, err, c.refused)
			}
		case err != nil:
			t.Errorf("%v: %v", c.args, err)
		case !maps.EqualFunc(l.proxy.Inspect, c.inspect, slices.Equal) || !strings.Contains(l.said(), c.said):
			t.Errorf("%v reads %v, saying %q", c.args, l.proxy.Inspect, l.said())
		case len(c.inspect) == 0 && strings.Contains(l.said(), "reads"):
			t.Errorf("%v reads nothing, and says %q", c.args, l.said())
		}
	}
}

// The authoring listener publishes its authorities beside its metrics, signed as the identity
// csi-driver-spiffe mounted, read again for each request since it is renewed; until one is mounted it
// says it cannot. The authorities it publishes are the ones it presents, and a listener that reads no
// host publishes nothing.
func TestTheEgressProxyPublishesItsAuthoritiesWhereItServesItsMetrics(t *testing.T) {
	dir := t.TempDir()
	l, err := parseEgressProxy([]string{"--inspect", "api.github.com=/copilot_internal/", "--identity-dir", dir,
		"--metrics-addr", "127.0.0.1:0"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	publish, err := l.authorities(nil)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = serveEgressMetrics(ctx, listener, publish, metricsIdle) }()
	get := func(path string) (int, []byte) {
		t.Helper()
		resp, err := http.Get("http://" + listener.Addr().String() + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, body
	}
	if code, _ := get("/authority"); code != http.StatusServiceUnavailable {
		t.Errorf("a listener with no identity mounted answered %d; want 503", code)
	}
	ca := spiffetest.NewCA(t)
	const id = "spiffe://cluster.local/ns/abom/sa/abom-egress-proxy"
	for range 2 {
		ca.MountIn(t, dir, id)
		code, body := get("/authority")
		if code != http.StatusOK {
			t.Fatalf("the publication answered %d %s", code, body)
		}
		said := signedAs(t, body, id)
		presented, err := l.proxy.Authority.Leaf("api.github.com")
		if err != nil {
			t.Fatal(err)
		}
		signed, err := x509.ParseCertificate(presented.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM([]byte(said.Current))
		if _, err := signed.Verify(x509.VerifyOptions{DNSName: "api.github.com", Roots: roots}); err != nil {
			t.Errorf("what the listener presents is not signed by the authority it publishes as current: %v", err)
		}
	}
	for path, want := range map[string]string{"/metrics": "abom_egress_tunnels_open", "/healthz": "ok"} {
		if code, body := get(path); code != http.StatusOK || !strings.Contains(string(body), want) {
			t.Errorf("%s answered %d beside the publication", path, code)
		}
	}

	plain, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = serveEgressMetrics(ctx, plain, nil, metricsIdle) }()
	resp, err := http.Get("http://" + plain.Addr().String() + "/authority")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a listener that reads nothing answered %d for its authorities", resp.StatusCode)
	}
}

// signedAs is what a publication says, once it verifies as signed by the identity its chain names, id.
func signedAs(t *testing.T, publication []byte, id string) egress.Published {
	t.Helper()
	var pub egress.Publication
	if err := json.Unmarshal(publication, &pub); err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(pub.Chain))
	if block == nil {
		t.Fatal("the publication names no chain")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := leaf.PublicKey.(*ecdsa.PublicKey)
	sum := sha256.Sum256(egress.PublicationMessage(pub.Body))
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != id || key == nil || !ecdsa.VerifyASN1(key, sum[:], pub.Signature) {
		t.Fatalf("the publication is not signed as the identity mounted now, %s", id)
	}
	var said egress.Published
	if err := json.Unmarshal(pub.Body, &said); err != nil {
		t.Fatal(err)
	}
	return said
}
