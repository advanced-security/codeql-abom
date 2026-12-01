package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/simgithub"
)

// runLag carries where ABOM's analysis stands, as its store records each repository's analyzed
// commit, to the simulator, which answers how far behind the commits it delivered that is.
func runLag(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("lag", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sf := addSimFlags(fs)
	from := fs.String("analyzed", "", "owner/repo and the commit ABOM analyzed it at, a tab between, a line each, "+
		"as psql -At prints them from the store's frontier; - reads standard input (required)")
	out := fs.String("out", "", "CSV file to append the reading to")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *from == "" {
		return errors.New("lag needs --analyzed")
	}
	sim, base, err := sf.client()
	if err != nil {
		return err
	}
	analyzed, err := readAnalyzed(*from)
	if err != nil {
		return err
	}
	var f simgithub.Freshness
	if err := call(ctx, sim, http.MethodPost, base+"/_sim/freshness", map[string]any{"analyzed": analyzed}, &f); err != nil {
		return err
	}
	mean := 0.0
	if f.CaughtUp > 0 {
		mean = f.CaughtUpLagSum / float64(f.CaughtUp)
	}
	fmt.Fprintf(stdout, "freshness: %d repositories changed during the run: %d fresh, %d stale (p95 %.0fs, oldest %.0fs), "+
		"%d not analyzed; %d changes caught up, %.0fs after landing on average\n",
		f.Changed, f.Fresh, f.Stale, f.StalenessP95, f.StalenessMax, f.Unanalyzed, f.CaughtUp, mean)
	if *out == "" {
		return nil
	}
	_, statErr := os.Stat(*out)
	w, err := os.OpenFile(*out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if errors.Is(statErr, os.ErrNotExist) {
		fmt.Fprintln(w, "time,changed,fresh,stale,unanalyzed,staleness_p50,staleness_p95,staleness_max,caught_up,caught_up_mean_lag")
	}
	fmt.Fprintf(w, "%s,%d,%d,%d,%d,%g,%g,%g,%d,%g\n", time.Now().UTC().Format(time.RFC3339), f.Changed, f.Fresh, f.Stale,
		f.Unanalyzed, f.StalenessP50, f.StalenessP95, f.StalenessMax, f.CaughtUp, mean)
	return w.Close()
}

// readAnalyzed reads each repository's analyzed commit; a repository with none has not been analyzed,
// and is left out rather than named at an empty commit.
func readAnalyzed(path string) (map[string]string, error) {
	in := io.Reader(os.Stdin)
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		in = f
	}
	out := map[string]string{}
	lines := bufio.NewScanner(in)
	for n := 1; lines.Scan(); n++ {
		line := strings.TrimRight(lines.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		repo, sha, ok := strings.Cut(line, "\t")
		if !ok || strings.TrimSpace(repo) == "" {
			return nil, fmt.Errorf("%s line %d is not owner/repo, a tab and a commit: %q", path, n, line)
		}
		if sha = strings.TrimSpace(sha); sha != "" {
			out[strings.TrimSpace(repo)] = sha
		}
	}
	return out, lines.Err()
}
