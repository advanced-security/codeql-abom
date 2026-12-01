package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/simgithub"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// runOracle checks the graph an ABOM drew of a world against what the world holds, edge for edge.
func runOracle(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("oracle", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wf := addWorldFlags(fs)
	sf := addSimFlags(fs)
	abom := fs.String("abom", "", "the ABOM server whose graph is checked (required)")
	out := fs.String("out", "", "file to write the whole report to as JSON")
	show := fs.Int("show", 20, "discrepancies and unread repositories to print")
	from := fs.String("analyzed", "", "owner/repo and the commit ABOM analyzed it at, as lag reads them; each repository "+
		"named is compared at that commit rather than at the simulator's now, which moves on while commits land")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *show < 0 {
		return fmt.Errorf("--show is how many to print, so it cannot be %d", *show)
	}
	if *abom == "" {
		return errors.New("oracle needs --abom")
	}
	sim, base, err := sf.client()
	if err != nil {
		return err
	}
	w, err := wf.world()
	if err != nil {
		return err
	}
	var identity simgithub.Identity
	if err := call(ctx, sim, http.MethodGet, base+"/_sim/identity", nil, &identity); err != nil {
		return err
	}
	if identity.World != w.ID {
		return fmt.Errorf("the simulator serves world %s and these flags make %s", identity.World, w.ID)
	}
	var g store.Graph
	if err := call(ctx, &http.Client{Timeout: requestLimit}, http.MethodGet,
		strings.TrimSuffix(*abom, "/")+"/api/graph/export?format=native", nil, &g); err != nil {
		return err
	}
	var analyzed map[string]string
	if *from != "" {
		if analyzed, err = readAnalyzed(*from); err != nil {
			return err
		}
	}
	report := simgithub.Compare(w, g, identity.Now, analyzed)
	if *out != "" {
		body, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(*out, append(body, '\n'), 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "world %s at %s: %d repositories compared, %d match; %d discrepancies; %d ABOM may read and did not; "+
		"%d edges to references GitHub rejects, not judged\n",
		w.ID, identity.Now.UTC().Format(time.RFC3339), report.Compared, report.Matching, len(report.Discrepancies),
		len(report.Unread), report.Unjudged)
	for _, d := range report.Discrepancies[:min(*show, len(report.Discrepancies))] {
		fmt.Fprintf(stdout, "  %s\n", d)
	}
	for _, r := range report.Unread[:min(*show, len(report.Unread))] {
		fmt.Fprintf(stdout, "  unread: %s\n", r)
	}
	if len(report.Discrepancies) > 0 {
		return fmt.Errorf("ABOM drew %d edges otherwise than world %s holds them", len(report.Discrepancies), w.ID)
	}
	return nil
}
