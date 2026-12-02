package main

import (
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/advanced-security/codeql-abom/internal/execution"
)

// A worker is capped at what it is given, so it cannot take the coordinator's or the database's
// CPU, and CodeQL inside it is told that budget rather than sizing itself from the node.
func TestAWorkerIsCappedAtItsBudgetAndCodeQLIsToldIt(t *testing.T) {
	for name, c := range map[string]struct {
		cpu, cpuLimit, memory string
		limited               bool
		args                  []string
	}{
		"limit defaults to the request": {"1", "", "2Gi", true, []string{"--threads", "1", "--ram", "1228"}},
		"a fraction of a core is one":   {"500m", "", "2Gi", true, []string{"--threads", "1", "--ram", "1228"}},
		"a higher limit sets threads":   {"1", "3", "4Gi", true, []string{"--threads", "3", "--ram", "2457"}},
		"no limit uses the request":     {"2", "0", "2Gi", false, []string{"--threads", "2", "--ram", "1228"}},
	} {
		t.Run(name, func(t *testing.T) {
			res, args, err := poolFlags{prefix: "worker-", cpu: c.cpu, cpuLimit: c.cpuLimit, memory: c.memory,
				timeout: time.Hour}.budget()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(args, c.args) {
				t.Errorf("args %v; want %v", args, c.args)
			}
			_, capped := res.Limits[corev1.ResourceCPU]
			if capped != c.limited {
				t.Errorf("CPU limited %v; want %v", capped, c.limited)
			}
			if res.Requests.Memory().Cmp(*res.Limits.Memory()) != 0 {
				t.Errorf("memory request %v and limit %v differ", res.Requests.Memory(), res.Limits.Memory())
			}
		})
	}
}

// A pool's budget is refused under the flag that set it: three pools are sized apart, and naming the
// crawl's flag for a test pool's mistake sends the fix to the wrong place.
func TestAPoolsBudgetIsRefusedUnderItsOwnFlag(t *testing.T) {
	ok := poolFlags{prefix: "test-worker-", cpu: "1", memory: "2Gi", timeout: time.Minute}
	for want, p := range map[string]poolFlags{
		"--test-worker-cpu: ":       {prefix: ok.prefix, cpu: "lots", memory: ok.memory, timeout: ok.timeout},
		"--test-worker-cpu-limit: ": {prefix: ok.prefix, cpu: ok.cpu, cpuLimit: "lots", memory: ok.memory, timeout: ok.timeout},
		"--test-worker-memory: ":    {prefix: ok.prefix, cpu: ok.cpu, memory: "lots", timeout: ok.timeout},
		"--test-worker-timeout ":    {prefix: ok.prefix, cpu: ok.cpu, memory: ok.memory},
	} {
		if _, _, err := p.budget(); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%+v: %v; want it refused as %q", p, err, want)
		}
	}
	if _, _, err := ok.budget(); err != nil {
		t.Errorf("%+v: %v", ok, err)
	}
}

// CodeQL is told 3/5 of a Job's memory and refuses to evaluate in less than 1075 MiB ("Evaluator heap
// must be at least 384.00 MiB"), so a pool too small for it is refused when the server starts rather
// than one Job at a time, and a worker told too little refuses to start.
func TestAPoolTooSmallForCodeQLIsRefusedAtStart(t *testing.T) {
	for memory, enough := range map[string]bool{"1280Mi": false, "1536Mi": false, "1791Mi": false, "1792Mi": true, "4Gi": true} {
		p := poolFlags{prefix: "worker-", cpu: "1", memory: memory, timeout: time.Hour}
		if _, _, err := p.budget(); (err == nil) != enough || (err != nil && !strings.HasPrefix(err.Error(), "--worker-memory")) {
			t.Errorf("a pool given %s for CodeQL answered %v; want it refused under --worker-memory: %v", memory, err, !enough)
		}
	}
	for ram, enough := range map[string]bool{"1074": false, "1075": true, "0": true} {
		if _, err := parseWorkerArgs([]string{"--ram", ram}, io.Discard); (err == nil) != enough {
			t.Errorf("a worker told --ram %s answered %v; want it refused: %v", ram, err, !enough)
		}
	}
}

// Every pool's Jobs are launched as the flags say, each pool by its own where it has one: the proxy
// that admits only the hosts that pool needs, the object store credentials only its attempts may use,
// the nodes set aside, a simulated GitHub's authority, and the attestor's size, a quantity left out
// keeping its default.
func TestEveryPoolIsLaunchedAsItsFlagsSay(t *testing.T) {
	placement := `{"nodeSelector":{"abom.github.com/nodes":"analysis"},` +
		`"tolerations":[{"key":"abom.github.com/analysis","operator":"Exists","effect":"NoSchedule"}]}`
	own := func(flag, value string) []string {
		var args []string
		for _, prefix := range []string{"worker-", "test-worker-", "run-worker-", "authoring-worker-"} {
			args = append(args, "--"+prefix+flag, value+prefix)
		}
		return args
	}
	for name, c := range map[string]struct {
		args  []string
		check func(p poolFlags, k *execution.Kubernetes) bool
	}{
		"each through its own proxy": {append(own("egress-proxy", "http://p/"), "--worker-no-proxy", "minio.abom.svc, .cluster.local"),
			func(p poolFlags, k *execution.Kubernetes) bool {
				return k.Proxy == "http://p/"+p.prefix && slices.Equal(k.NoProxy, []string{"minio.abom.svc", ".cluster.local"})
			}},
		"each with its own object store credentials": {own("s3-secret", "abom-s3-"),
			func(p poolFlags, k *execution.Kubernetes) bool {
				return len(k.EnvFrom) == 1 && k.EnvFrom[0].SecretRef.Name == "abom-s3-"+p.prefix
			}},
		"with the SDK's own credentials where none are named": {nil,
			func(_ poolFlags, k *execution.Kubernetes) bool { return len(k.EnvFrom) == 0 }},
		"on the nodes set aside": {[]string{"--worker-placement", placement},
			func(_ poolFlags, k *execution.Kubernetes) bool {
				got := k.Placement
				return got.NodeSelector["abom.github.com/nodes"] == "analysis" && len(got.Tolerations) == 1 &&
					got.Tolerations[0].Key == "abom.github.com/analysis" && got.Tolerations[0].Effect == "NoSchedule"
			}},
		"trusting a simulated GitHub's authority": {[]string{"--worker-authority", "abom-sim-ca"},
			func(_ poolFlags, k *execution.Kubernetes) bool { return k.Authority == "abom-sim-ca" }},
		"trusting what the image does": {nil,
			func(_ poolFlags, k *execution.Kubernetes) bool { return k.Authority == "" }},
		"with the attestor's requests": {[]string{"--attestor-cpu", "20m", "--attestor-memory", "48Mi"},
			func(_ poolFlags, k *execution.Kubernetes) bool { return attestorIs(k, "20m", "48Mi", "1Gi") }},
		"pulled as the coordinator's image is": {[]string{"--worker-image-pull-policy", "Always"},
			func(_ poolFlags, k *execution.Kubernetes) bool { return k.PullPolicy == corev1.PullAlways }},
		"pulled as the cluster's default for the tag": {nil,
			func(_ poolFlags, k *execution.Kubernetes) bool { return k.PullPolicy == "" }},
		"with the attestor's limit": {[]string{"--attestor-memory-limit", "512Mi"},
			func(_ poolFlags, k *execution.Kubernetes) bool { return attestorIs(k, "10m", "32Mi", "512Mi") }},
	} {
		t.Run(name, func(t *testing.T) {
			fs := flag.NewFlagSet("serve", flag.ContinueOnError)
			cfg := addExecutorFlags(fs)
			if err := fs.Parse(c.args); err != nil {
				t.Fatal(err)
			}
			k := cluster{c: *cfg, client: fake.NewSimpleClientset(), namespace: "abom", stdout: io.Discard}
			for _, p := range []poolFlags{cfg.analysis, cfg.tests, cfg.runs, cfg.authoring} {
				r, err := k.newPool(context.Background(), p, nil)
				if err != nil {
					t.Fatal(err)
				}
				if launcher := r.Launch.(*execution.Kubernetes); !c.check(p, launcher) {
					t.Errorf("%v launches the %s pool's Jobs as %+v", c.args, p.name, launcher)
				}
			}
		})
	}
}

// Every pool checks what your pack locks against the package cache --worker-package-cache names: by
// default the image's own, under the home it runs with, and none where it is named empty.
func TestEveryPoolChecksYourPackAgainstThePackageCacheNamed(t *testing.T) {
	t.Setenv("HOME", "/home/abom")
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"the image's own":   {nil, filepath.Join("/home/abom", ".codeql", "packages")},
		"the one you name":  {[]string{"--worker-package-cache", "/opt/packages"}, "/opt/packages"},
		"none, named empty": {[]string{"--worker-package-cache="}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			fs := flag.NewFlagSet("serve", flag.ContinueOnError)
			cfg := addExecutorFlags(fs)
			if err := fs.Parse(c.args); err != nil {
				t.Fatal(err)
			}
			k := cluster{c: *cfg, client: fake.NewSimpleClientset(), namespace: "abom", stdout: io.Discard}
			for _, p := range []poolFlags{cfg.analysis, cfg.tests, cfg.runs, cfg.authoring} {
				r, err := k.newPool(context.Background(), p, nil)
				if err != nil {
					t.Fatal(err)
				}
				if r.Packages != c.want {
					t.Errorf("%v checks the %s pool's packs against %q, want %q", c.args, p.name, r.Packages, c.want)
				}
			}
		})
	}
}

func attestorIs(k *execution.Kubernetes, cpu, memory, limit string) bool {
	got := k.AttestorResources
	return got.Requests.Cpu().String() == cpu && got.Requests.Memory().String() == memory && got.Limits.Memory().String() == limit
}

// A flag no pool can launch by is refused under its own name: a placement dropped leaves every Job
// waiting on a tainted node group, and an attestor's limit dropped lets one holding a large output take
// what the node has.
func TestAFlagNoPoolCanLaunchByIsRefusedUnderItsName(t *testing.T) {
	for _, c := range []struct{ flag, value string }{
		{"worker-placement", "nodes=analysis"}, {"worker-placement", `{"nodeSelecter":{"a":"b"}}`},
		{"worker-placement", `{"tolerations":{}}`}, {"attestor-cpu", "lots"}, {"attestor-memory", "1 gig"},
		{"attestor-memory-limit", "0"}, {"worker-image-pull-policy", "Sometimes"},
	} {
		fs := flag.NewFlagSet("serve", flag.ContinueOnError)
		cfg := addExecutorFlags(fs)
		if err := fs.Parse([]string{"--" + c.flag, c.value}); err != nil {
			t.Fatal(err)
		}
		k := cluster{c: *cfg, client: fake.NewSimpleClientset(), namespace: "abom", stdout: io.Discard}
		if _, err := k.newPool(context.Background(), cfg.analysis, nil); err == nil || !strings.Contains(err.Error(), "--"+c.flag) {
			t.Errorf("--%s %q: %v; want it refused under its flag", c.flag, c.value, err)
		}
	}
}

// Every pool watches its own Jobs and pods rather than asking for each Job in turn, which at a hundred
// attempts is the client's whole budget of requests.
func TestEveryPoolWatchesItsOwnJobsAndPods(t *testing.T) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	c := addExecutorFlags(fs)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	client := fake.NewSimpleClientset()
	k := cluster{c: *c, client: client, namespace: "abom", stdout: io.Discard}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := k.newPool(ctx, c.analysis, nil); err != nil {
		t.Fatal(err)
	}

	watched := map[string]bool{}
	for _, a := range client.Actions() {
		if w, ok := a.(k8stesting.WatchAction); ok && strings.Contains(w.GetWatchRestrictions().Labels.String(), "abom.github.com/pool="+c.analysis.name) {
			watched[a.GetResource().Resource] = true
		}
	}
	if !watched["jobs"] || !watched["pods"] {
		t.Errorf("the %s pool watches %v; want its jobs and pods", c.analysis.name, watched)
	}
}

// A session's pod has no DNS, and its NetworkPolicy gives it none either: a pod that put a nameserver of
// its own in its resolver would still reach no DNS server, which would otherwise be a way out the egress
// proxy never sees. The authoring pool is the one whose pods run an agent, and the rule every other pool
// reaches DNS by is rendered only for a pool that does not.
func TestTheAuthoringPoolsNetworkPolicyGivesItNoDNS(t *testing.T) {
	templates := filepath.Join(repoRoot(t), "infra", "k8s", "helm", "codeql-abom", "templates")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(templates, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	_, pools, _ := strings.Cut(read("_helpers.tpl"), `define "abom.pools"`)
	pools, _, _ = strings.Cut(pools, "{{- end -}}")
	for _, line := range strings.Split(pools, "\n") {
		if strings.Contains(line, "key: authoring,") != strings.Contains(line, "agent: true") {
			t.Errorf("a pool runs an agent other than the authoring pool, or the authoring pool runs none: %s", line)
		}
	}
	policy, _, _ := strings.Cut(read("networkpolicy.yaml"), "\n---\n")
	before, rule, found := strings.Cut(policy, "k8s-app: kube-dns")
	if !found {
		t.Fatal("the workers' NetworkPolicy reaches no DNS at all; this test no longer reads it as it is written")
	}
	guard := before[strings.LastIndex(before, "{{"):]
	if !strings.HasPrefix(guard, "{{- if not $pool.agent }}") || !strings.Contains(rule, "{{- end }}") {
		t.Errorf("the workers' DNS rule is not rendered only for a pool that runs no agent: %q", guard)
	}
}
