package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/egress"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// egressListener is what egress-proxy was told: where it listens, the proxy it serves there, and
// where it serves what it did.
type egressListener struct {
	addr, metrics string
	proxy         *egress.Proxy
}

// runEgressProxy forwards each pool's tunnels to the hosts that pool names and refuses, and records,
// everything else. Which pods reach it is the NetworkPolicy's to say, and it reaches an allowed name
// only at public addresses.
func runEgressProxy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	l, err := parseEgressProxy(args, stderr)
	if err != nil {
		return err
	}
	l.proxy.Log = stdout
	fmt.Fprintln(stdout, l.said())
	if l.metrics != "" {
		go func() {
			listener, err := net.Listen("tcp", l.metrics)
			if err == nil {
				err = serveEgressMetrics(ctx, listener)
			}
			if err != nil {
				fmt.Fprintf(stderr, "egress-proxy: metrics on %s: %v\n", l.metrics, err)
			}
		}()
	}
	return egress.Listen(ctx, l.addr, l.proxy)
}

func parseEgressProxy(args []string, stderr io.Writer) (egressListener, error) {
	fs := flag.NewFlagSet("egress-proxy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", ":3128", "address to listen on")
	allow := fs.String("allow", strings.Join(egress.CopilotHosts, ","),
		"comma-separated hosts tunnels may reach; a leading dot allows a suffix")
	private := fs.String("private", "",
		"comma-separated host:port destinations reached at a private address: a simulated GitHub, never a real one")
	metrics := fs.String("metrics-addr", "",
		"address for a second listener serving only /healthz and /metrics, for a scraper rather than a tunnel's client")
	if err := fs.Parse(args); err != nil {
		return egressListener{}, err
	}
	if fs.NArg() > 0 {
		return egressListener{}, errors.New("egress-proxy: takes no arguments")
	}
	hosts := splitList(*allow)
	if len(hosts) == 0 {
		return egressListener{}, errors.New("egress-proxy: name at least one host tunnels may reach")
	}
	destinations := splitList(*private)
	for _, d := range destinations {
		if host, port, err := net.SplitHostPort(d); err != nil || host == "" || !numeric(port) {
			return egressListener{}, fmt.Errorf("egress-proxy: --private takes host:port destinations, and %q is not one", d)
		}
	}
	return egressListener{addr: *addr, metrics: *metrics, proxy: &egress.Proxy{Allow: hosts, Private: destinations}}, nil
}

// said is how the listener says what it reaches as it starts.
func (l egressListener) said() string {
	reach := ""
	if len(l.proxy.Private) > 0 {
		reach = fmt.Sprintf(", and %s at a private address", strings.Join(l.proxy.Private, ", "))
	}
	return fmt.Sprintf("egress-proxy: tunnels from %s reach only %s, on port 443, at public addresses%s", l.addr,
		strings.Join(l.proxy.Allow, ", "), reach)
}

// serveEgressMetrics serves what the listener did on a port of its own, for a scraper rather than a
// tunnel's client, until ctx ends.
func serveEgressMetrics(ctx context.Context, l net.Listener) error {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", telemetry.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// numeric reports whether s is a port number.
func numeric(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n > 0 && n < 65536
}
