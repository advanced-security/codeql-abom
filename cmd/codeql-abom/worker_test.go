package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/execution"
	"github.com/advanced-security/codeql-abom/internal/expand"
)

// A Job's command line is written in internal/execution and read by this command, so a flag renamed
// on either side would stop every worker at its first argument. The Job's arguments parse as the
// worker's own, naming the directories its volumes are mounted at.
func TestAWorkerJobsCommandLineIsTheWorkersOwn(t *testing.T) {
	client := fake.NewSimpleClientset()
	k := &execution.Kubernetes{Client: client, Namespace: "abom", Image: "abom:dev", Pool: "discovery",
		Deadline: time.Hour, Args: []string{"--threads", "2", "--ram", "3072"}}
	ctx := context.Background()
	if err := k.Start(ctx, execution.Launch{Attempt: "0123456789abcdef01", Grant: authz.Envelope{PayloadType: authz.PayloadType}}); err != nil {
		t.Fatal(err)
	}
	jobs, err := client.BatchV1().Jobs("abom").List(ctx, metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 1 {
		t.Fatalf("jobs = %d, %v", len(jobs.Items), err)
	}
	pod := jobs.Items[0].Spec.Template.Spec
	if len(pod.InitContainers) == 0 || len(pod.Containers) == 0 {
		t.Fatalf("the Job runs %d sidecars and %d containers", len(pod.InitContainers), len(pod.Containers))
	}
	worker, attestor := pod.Containers[0], pod.InitContainers[0]
	if len(worker.Args) == 0 || worker.Args[0] != "worker" || len(attestor.Args) == 0 || attestor.Args[0] != "attestor" {
		t.Fatalf("the Job runs %v beside %v; want the worker and its attestor", worker.Args, attestor.Args)
	}
	c, err := parseWorkerArgs(worker.Args[1:], io.Discard)
	if err != nil {
		t.Fatalf("the worker cannot read the Job's arguments %v: %v", worker.Args[1:], err)
	}
	if wm := mountsOf(worker); c.attestor != wm["attest"]+"/attestor.sock" || c.workDir != wm["scratch"] || c.threads != 2 || c.ram != 3072 {
		t.Errorf("the worker reads %+v from a container that mounts %v", c, wm)
	}
	a, err := parseAttestorArgs(attestor.Args[1:], io.Discard)
	if err != nil {
		t.Fatalf("the attestor cannot read the Job's arguments %v: %v", attestor.Args[1:], err)
	}
	if am := mountsOf(attestor); a.grant != am["grant"]+"/grant.json" || a.trust != am["trust"] || a.svid != am["spiffe"] ||
		a.socket != c.attestor {
		t.Errorf("the attestor reads %+v from a container that mounts %v", a, am)
	}
}

// mountsOf maps each of the container's volumes to where it is mounted.
func mountsOf(c corev1.Container) map[string]string {
	out := map[string]string{}
	for _, m := range c.VolumeMounts {
		out[m.Name] = m.MountPath
	}
	return out
}

// What an attempt is lent reaches its pod in the environment, which every process it starts would
// inherit: the attestor's key, the worker's read token and the token the agent's CLI admits the worker
// with are each read once and are gone after.
func TestWhatAnAttemptIsLentIsTakenOutOfItsEnvironment(t *testing.T) {
	t.Run("the attestor's key", func(t *testing.T) {
		key, err := authz.NewECDSAKey("attempt:")
		if err != nil {
			t.Fatal(err)
		}
		private, err := key.PrivatePEM()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(execution.AttemptKeySecret, private)
		if got, err := takeAttemptKey(); err != nil || got.PublicPEM() != key.PublicPEM() {
			t.Fatalf("the attestor took %v, %v", got, err)
		}
		if left, ok := os.LookupEnv(execution.AttemptKeySecret); ok {
			t.Errorf("the attempt's key is still in the environment: %d bytes", len(left))
		}
	})
	t.Run("the worker's token, refused", func(t *testing.T) {
		t.Setenv(execution.TokenSecret, "ghs_expired")
		lent := takeLentToken()
		if lent.Reject("ghs_expired") {
			t.Error("the worker claimed another token than the one it was lent")
		}
		denied := fmt.Errorf("%w: cloning octo/lib: fatal: Authentication failed", expand.ErrUnavailable)
		if err := lent.answer(denied); !errors.Is(err, execution.ErrLentTokenRefused) || expand.IsUnavailable(err) {
			t.Errorf("git refusing the lent token answered %v; want it named, and not as the repository's", err)
		}
	})
	t.Run("the worker's token", func(t *testing.T) {
		t.Setenv(execution.TokenSecret, "ghs_lent")
		if token, _, err := takeLentToken().Token(context.Background(), "octo"); err != nil || token != "ghs_lent" {
			t.Fatalf("the worker took %q, %v", token, err)
		}
		if _, ok := os.LookupEnv(execution.TokenSecret); ok {
			t.Error("the lent token is still in the environment")
		}
	})
	t.Run("the agent's connection", func(t *testing.T) {
		t.Setenv(execution.AgentURLVariable, "http://127.0.0.1:3000")
		t.Setenv(execution.AgentConnectionSecret, "c0nn")
		if agent := takeAgentConnection(); agent.URL != "http://127.0.0.1:3000" || agent.Token != "c0nn" {
			t.Fatalf("the worker took %+v", agent)
		}
		if _, ok := os.LookupEnv(execution.AgentConnectionSecret); ok {
			t.Error("the token the agent's CLI admits the worker with is still in the environment")
		}
	})
}
