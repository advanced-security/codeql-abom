// Command abom-sim serves a synthetic enterprise as GitHub serves an organization, so ABOM can be run
// at the scale it is built for against repositories nobody owns.
//
// A development and test tool: it is never part of an ABOM release, and nothing it serves is real.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "abom-sim: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	usage := "usage: abom-sim serve|app|tls|clock|oracle|lag|report [flags]"
	if len(args) == 0 {
		return fmt.Errorf("%s", usage)
	}
	switch args[0] {
	case "serve":
		return runServe(ctx, args[1:], stdout, stderr)
	case "app":
		return runApp(args[1:], stdout, stderr)
	case "tls":
		return runTLS(args[1:], stdout, stderr)
	case "clock":
		return runClock(ctx, args[1:], stdout, stderr)
	case "oracle":
		return runOracle(ctx, args[1:], stdout, stderr)
	case "lag":
		return runLag(ctx, args[1:], stdout, stderr)
	case "report":
		return runReport(ctx, args[1:], stdout, stderr)
	}
	return fmt.Errorf("%s; %q is none of them", usage, args[0])
}
