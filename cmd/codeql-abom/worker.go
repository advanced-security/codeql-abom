package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sync/atomic"

	"github.com/advanced-security/codeql-abom/internal/execution"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/runner"
)

// takeLentToken reads the token a coordinator lent this attempt, if any, and leaves it gone from what git
// and CodeQL, which read the repository, would inherit. One is lent only for the task's own repository.
func takeLentToken() *lentToken {
	t := os.Getenv(execution.TokenSecret)
	_ = os.Unsetenv(execution.TokenSecret)
	if t == "" {
		return nil
	}
	return &lentToken{TokenSource: ghapp.Static(t)}
}

// lentToken is the one token an attempt is lent, which nothing here can replace: git refusing it, as
// it does one that expired while the Job waited for a node, is remembered rather than read as the
// repository's answer.
type lentToken struct {
	ghapp.TokenSource
	refused atomic.Bool
}

func (l *lentToken) Reject(string) bool {
	l.refused.Store(true)
	return false
}

// source is the token source a checkout reads with: none where nothing was lent.
func (l *lentToken) source() ghapp.TokenSource {
	if l == nil {
		return nil
	}
	return l
}

// answer is err, or, once git refused the lent token, that refusal for the coordinator to retry with
// another, carrying err's words and none of its class.
func (l *lentToken) answer(err error) error {
	if err == nil || l == nil || !l.refused.Load() {
		return err
	}
	return fmt.Errorf("%w: %s", execution.ErrLentTokenRefused, err.Error())
}

type workerConfig struct {
	attestor, workDir, codeql string
	threads, ram              int
}

// parseWorkerArgs reads the worker's flags, which execution.Kubernetes writes into every Job.
func parseWorkerArgs(args []string, stderr io.Writer) (workerConfig, error) {
	var c workerConfig
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.attestor, "attestor", "", "socket of the attestor holding this attempt's grant and secrets")
	fs.StringVar(&c.workDir, "work-dir", os.TempDir(), "scratch directory for the checkout and database")
	fs.StringVar(&c.codeql, "codeql", "codeql", "path to the CodeQL CLI")
	fs.IntVar(&c.threads, "threads", 0, "CodeQL threads; 0 uses every core the pod has")
	fs.IntVar(&c.ram, "ram", 0, "CodeQL RAM budget in MB; 0 lets CodeQL decide")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if err := enoughForCodeQL(int64(c.ram)); err != nil {
		return c, fmt.Errorf("worker: --ram: %w", err)
	}
	return c, nil
}

// workerJVM keeps a worker's JVMs from compiling themselves past their quick first tier: its CodeQL
// processes are short and held to the Job's CPU limit, where the optimizing compiler costs more than it
// saves.
var workerJVM = []string{"-XX:TieredStopAtLevel=1"}

// workerRunner is how a worker runs CodeQL.
func workerRunner(c workerConfig) *runner.Runner {
	r := runner.New(runner.Settings{CodeQLPath: c.codeql, Threads: c.threads, RAMMB: c.ram, JVM: workerJVM})
	r.Lock = runner.SharedLock()
	return r
}

// runWorker does one granted attempt: fetch, build, query, and hand what it made to its attestor,
// which verified the grant and holds everything the attempt signs and writes with.
func runWorker(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	c, err := parseWorkerArgs(args, stderr)
	if err != nil {
		return err
	}
	if c.attestor == "" {
		return errors.New("worker: name the attestor's socket with --attestor")
	}
	attestor := execution.DialAttestor(c.attestor)
	r := workerRunner(c)
	lent := takeLentToken()
	e := &expand.Expander{Fetcher: &expand.Checkout{Tokens: lent.source()}, Builder: r, CodeQL: r, Analyzer: r,
		Decode: expand.Decoder(r.Decode)}
	analyze := func(ctx context.Context, t expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
		out, err := e.AnalyzeTask(ctx, t, dir)
		return out, lent.answer(err)
	}
	w := &execution.Worker{Attestor: attestor, Analyze: analyze, Dir: c.workDir,
		// The pack the grant bound is the only operator pack this process ever sees.
		Pack: func(ctx context.Context, root string) error {
			runner.SetCustomPackRoot(root)
			return r.InstallPack(ctx)
		},
		Test: func(ctx context.Context, _ string, tests []string) (runner.TestResult, error) {
			return r.RunTests(ctx, tests)
		}}
	if err := w.Run(ctx); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "worker: finished its attempt, and its attestor signed the result")
	return nil
}
