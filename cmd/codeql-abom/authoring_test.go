package main

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/advanced-security/codeql-abom/internal/agentnet"
	"github.com/advanced-security/codeql-abom/internal/authoringpool"
	"github.com/advanced-security/codeql-abom/internal/execution"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/spiffetest"
	"github.com/advanced-security/codeql-abom/internal/store/storetest"
)

// Nobody watches each session in a cluster, so there a session is bounded at 500 AI credits unless a
// limit was given, and 0 given is no limit. The Copilot CLI refuses a limit under 30, so one is
// refused before any session could fail on it, in either place; and at least one session works at once.
func TestSessionCreditsAreBoundedInAClusterAndNeverBelowWhatTheCLITakes(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		credits float64
		refused string
	}{
		{args: []string{"--executor", "kubernetes"}, credits: 500},
		{args: []string{"--executor", "kubernetes", "--authoring-credits", "0"}, credits: 0},
		{args: []string{"--executor", "kubernetes", "--authoring-credits", "120"}, credits: 120},
		{args: nil, credits: 0},
		{args: []string{"--authoring-credits", "10"}, refused: "30"},
		{args: []string{"--executor", "kubernetes", "--authoring-credits", "29.5"}, refused: "30"},
		{args: []string{"--authoring-credits", "-1"}, refused: "credits"},
		{args: []string{"--authoring-concurrency", "0"}, refused: "concurrency"},
	} {
		cfg, err := parseServeArgs(append([]string{"--db", "abom.db"}, tc.args...), io.Discard)
		switch {
		case tc.refused != "":
			if err == nil || !strings.Contains(err.Error(), tc.refused) {
				t.Errorf("%v answered %v; want it refused naming %s", tc.args, err, tc.refused)
			}
		case err != nil:
			t.Errorf("%v: %v", tc.args, err)
		case cfg.authoring.credits != tc.credits:
			t.Errorf("%v bounds a session at %v credits, want %v", tc.args, cfg.authoring.credits, tc.credits)
		}
	}
}

// A cluster's sessions reach Copilot through the authoring listeners and nowhere else: its pool asks
// them whether a session can begin, and without them every session is refused, naming what to set. That
// refusal, and one where the listeners cannot be watched, lasts as long as serve runs, so a session
// waiting ends with it rather than wait for ever.
func TestAClustersSessionsReachCopilotOnlyThroughItsListeners(t *testing.T) {
	ca := spiffetest.NewCA(t)
	k := cluster{c: executorConfig{trustDomain: "cluster.local", egressServiceAccount: "abom-egress-proxy",
		authoring: poolFlags{name: "authoring", proxy: "http://abom-egress-proxy:3128"}},
		client: fake.NewSimpleClientset(), namespace: "abom", roots: ca.Pool(), stdout: io.Discard}
	listeners, ok := k.listeners(t.Context()).(*agentnet.Listeners)
	if !ok || listeners.Service != "abom-egress-proxy" || listeners.Port != "authoring" || listeners.Publishing != "authoring-m" ||
		listeners.Identity != "spiffe://cluster.local/ns/abom/sa/abom-egress-proxy" ||
		!slices.Equal(listeners.Hosts, []string{"api.github.com"}) {
		t.Fatalf("a cluster's sessions are pinned to %+v", listeners)
	}
	srv := &serve.Server{}
	mint := func(context.Context, bool) (string, time.Time, error) { return "", time.Time{}, errors.New("unused") }
	wireAuthoring(authoringOptions{concurrency: 1, mint: mint}, started{}, storetest.Open(t), nil,
		pools{authoring: &execution.Runner{}, egress: listeners}, srv, io.Discard)
	pool, ok := srv.Authoring.(*authoringpool.Pool)
	if !ok || pool.Egress != listeners {
		t.Fatalf("a cluster's sessions are %T, reaching Copilot through %v", srv.Authoring, pool)
	}
	if err := pool.Refusal(); err == nil || !strings.Contains(err.Error(), "no listener of the egress proxy for authoring sessions is ready") {
		t.Errorf("with no listener ready a session is refused as %v", err)
	}
	var lasting authoringpool.Lasting
	if err := pool.Refusal(); errors.As(err, &lasting) {
		t.Errorf("a refusal while no listener is ready lasts: %v", err)
	}
	for _, proxy := range []string{"", "http://abom-egress-proxy.abom.svc:3128", "http://10.244.1.5:3128", "https://abom-egress-proxy:3128",
		"http://abom-egress-proxy"} {
		k.c.authoring.proxy = proxy
		err := k.listeners(t.Context()).Refusal()
		if err == nil || !strings.Contains(err.Error(), "--authoring-worker-egress-proxy") || !errors.As(err, &lasting) {
			t.Errorf("with --authoring-worker-egress-proxy=%q sessions are refused as %v; want for as long as serve runs", proxy, err)
		}
	}
	forbidden := fake.NewSimpleClientset()
	forbidden.PrependReactor("list", "endpointslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "discovery.k8s.io", Resource: "endpointslices"},
			"", errors.New("RBAC: no list"))
	})
	k.client, k.c.authoring.proxy = forbidden, "http://abom-egress-proxy:3128"
	if err := k.listeners(t.Context()).Refusal(); err == nil || !strings.Contains(err.Error(), "cannot be watched") ||
		!errors.As(err, &lasting) {
		t.Errorf("a coordinator not allowed to watch the listeners refuses sessions as %v; want for as long as serve runs", err)
	}
}

// A session in a cluster trusts the authorities its listener published as it launched for a period, so
// a session allowed longer than that would outlive what its agent trusts, and is refused as serve starts.
func TestASessionInAClusterLastsNoLongerThanItsListenersAuthoritiesAreTrusted(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		refused bool
	}{
		{args: []string{"--executor", "kubernetes", "--authoring-worker-timeout", "8h"}},
		{args: []string{"--executor", "kubernetes", "--authoring-worker-timeout", "8h1s"}, refused: true},
		{args: []string{"--authoring-worker-timeout", "9h"}},
	} {
		_, err := parseServeArgs(append([]string{"--db", "abom.db"}, tc.args...), io.Discard)
		if tc.refused != (err != nil) || err != nil && !strings.Contains(err.Error(), "8h0m0s") {
			t.Errorf("%v answered %v; refused %v", tc.args, err, tc.refused)
		}
	}
}
