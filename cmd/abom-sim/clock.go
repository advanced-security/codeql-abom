package main

import (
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

// runClock sets how fast the world's clock runs, keeps where it stands as world@time, and reads back
// where a kept one stood, so a run goes on from where the last left the world.
func runClock(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("clock", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sf := addSimFlags(fs)
	accel := fs.Float64("accel", 0, "simulated seconds a second the clock runs at from now on; 0 holds it")
	save := fs.String("save", "", "file to keep where the clock stands in, as world@time, after any --accel")
	resume := fs.String("resume", "", "file --save kept: prints the world@time it holds for serve --start-at, and nothing "+
		"where none was kept")
	if err := fs.Parse(args); err != nil {
		return err
	}
	setting := false
	fs.Visit(func(f *flag.Flag) { setting = setting || f.Name == "accel" })
	if *resume != "" {
		if setting || *save != "" {
			return errors.New("clock: --resume reads a kept clock, and moves none")
		}
		return printResume(*resume, stdout)
	}
	if !setting && *save == "" {
		return errors.New("clock: name --accel, --save or --resume")
	}
	sim, base, err := sf.client()
	if err != nil {
		return err
	}
	if setting {
		if err := call(ctx, sim, http.MethodPost, base+"/_sim/clock", map[string]float64{"accel": *accel}, nil); err != nil {
			return err
		}
	}
	if *save == "" {
		return nil
	}
	var identity simgithub.Identity
	if err := call(ctx, sim, http.MethodGet, base+"/_sim/identity", nil, &identity); err != nil {
		return err
	}
	// Written whole before it replaces the last, so an interrupted run never leaves half a clock.
	kept := *save + ".new"
	if err := os.WriteFile(kept, []byte(identity.World+"@"+identity.Now.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(kept, *save)
}

func printResume(path string, stdout io.Writer) error {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	spec := strings.TrimSpace(string(body))
	if spec == "" {
		return nil
	}
	if _, _, err := parseStart(spec); err != nil {
		return fmt.Errorf("clock: %s holds %w", path, err)
	}
	_, err = fmt.Fprintln(stdout, spec)
	return err
}
