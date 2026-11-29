// Package runner extracts CodeQL databases and evaluates queries against them locally.
//
// Running locally is what frees ABOM from the GitHub MRVA backend's query-kind restrictions:
// the table query that produces the dependency graph has no `@kind`, so it yields BQRS but no
// SARIF, and only local evaluation guarantees the BQRS is available.
package runner

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// databaseMarker is the file that identifies the root of an extracted CodeQL database.
const databaseMarker = "codeql-database.yml"

// Runner evaluates CodeQL queries with the CodeQL CLI.
type Runner struct {
	// CodeQLPath is the CLI to invoke. Empty means "codeql" from PATH.
	CodeQLPath string
	// Threads passed to the CLI; zero lets CodeQL choose.
	Threads int
	// RAMMB caps evaluator memory; zero lets CodeQL choose. Worth setting when many workers
	// share one machine, since the default sizes itself against total system memory.
	RAMMB int
	// Lock serializes the invocations that share CodeQL's compilation cache. Nil means none,
	// which is right for a one-shot command with nothing to contend with.
	Lock *Lock
	// Offline refuses to install a pack without a lock: installing reaches a registry even when
	// every dependency is cached, and a Demo must reach none.
	Offline bool
	// Server answers the small commands from one long-lived JVM. Nil runs every command as its
	// own process, which is what a one-shot invocation wants.
	Server *CLIServer
	// Evaluator runs the BQRS lane against a session that outlives the repository. Nil evaluates
	// each batch in its own process.
	Evaluator Evaluator

	// ThreatModel widens which sources count as tainted. Empty takes CodeQL's default, which is
	// remote sources alone.
	//
	// Analyzing our own code has to name `local`, because that is what this repository's Default
	// Setup is configured with and an analysis evaluating fewer sources than the one that reports
	// is a gate that passes what CI then fails. Two path-injection alerts were found that way,
	// against a selfcheck reporting zero.
	//
	// Deliberately not set on the crawl: what ABOM records about somebody else's action is a
	// product decision, and widening it here would silently change what every repository reports.
	ThreatModel string

	// CodeScanningConfig names a code scanning configuration whose `paths-ignore` the extractor
	// applies. Empty extracts everything.
	//
	// The other half of matching Default Setup: without it a selfcheck is *stricter* than the
	// analysis that reports, and fails on a file the repository has already agreed to exclude.
	// `theme.test.js` evaluates its subject with `new Function`, which is `js/code-injection`.
	CodeScanningConfig string

	// JVM are options for the JVM each CodeQL process starts in, such as how much it compiles itself.
	JVM []string

	versionState
}

// Settings are what every CodeQL process a runner starts is given, its long-lived servers among them.
type Settings struct {
	CodeQLPath string
	Threads    int
	RAMMB      int
	JVM        []string
}

// New is a runner whose small commands and BQRS lane are each answered by one long-lived process,
// both started with the settings every other process is.
func New(s Settings) *Runner {
	return &Runner{CodeQLPath: s.CodeQLPath, Threads: s.Threads, RAMMB: s.RAMMB, JVM: s.JVM,
		Server:    &CLIServer{CodeQLPath: s.CodeQLPath, JVM: s.JVM},
		Evaluator: &QueryServer{CodeQLPath: s.CodeQLPath, Threads: s.Threads, RAMMB: s.RAMMB, JVM: s.JVM}}
}

// Close ends the long-lived processes the runner keeps.
func (r *Runner) Close() error {
	if r.Server != nil {
		_ = r.Server.Close()
	}
	if q, ok := r.Evaluator.(*QueryServer); ok {
		_ = q.Close()
	}
	return nil
}

// jvm is options as the CLI hands them to its JVM, which it reads only before a "--".
func jvm(options []string) []string {
	out := make([]string, 0, len(options))
	for _, o := range options {
		out = append(out, "-J="+o)
	}
	return out
}

// limitArgs are the threads and memory a CodeQL process may use; unset leaves them to CodeQL.
func limitArgs(threads, ramMB int) []string {
	var out []string
	if threads > 0 {
		out = append(out, fmt.Sprintf("--threads=%d", threads))
	}
	if ramMB > 0 {
		out = append(out, fmt.Sprintf("--ram=%d", ramMB))
	}
	return out
}

// limits are the threads and memory each evaluating or extracting command is given.
func (r *Runner) limits() []string { return limitArgs(r.Threads, r.RAMMB) }

// command is the CodeQL process for args, its JVM options placed before the first option, where the
// CLI reads them whatever the command.
func (r *Runner) command(ctx context.Context, args ...string) *exec.Cmd {
	at := slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") })
	if at < 0 {
		at = len(args)
	}
	return exec.CommandContext(ctx, r.codeql(), slices.Concat(args[:at], jvm(r.JVM), args[at:])...)
}

func (r *Runner) codeql() string {
	if r.CodeQLPath == "" {
		return "codeql"
	}
	return r.CodeQLPath
}

// RunQuery evaluates queryPath against the database at dbPath, writing BQRS to outputPath.
func (r *Runner) RunQuery(ctx context.Context, dbPath, queryPath, outputPath string) error {
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return fmt.Errorf("creating output directory: %w", err)
	}

	args := slices.Concat([]string{"query", "run", "--database=" + dbPath, "--output=" + outputPath},
		r.limits(), []string{queryPath})

	release, err := r.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()

	cmd := r.command(ctx, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return fmt.Errorf("codeql query run %s: %w", queryPath, err)
		}
		return fmt.Errorf("codeql query run %s: %w: %s", queryPath, err, msg)
	}
	return nil
}

// Extract unpacks a CodeQL database archive into destDir and returns the directory holding
// codeql-database.yml.
//
// Archive entries are validated against destDir before anything is written, because the
// archive is fetched from a remote API and a crafted entry name would otherwise be able to
// write anywhere the process can reach.
func Extract(zipPath, destDir string) (string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", fmt.Errorf("opening %s: %w", zipPath, err)
	}
	defer func() { _ = zr.Close() }()

	root, err := filepath.Abs(destDir)
	if err != nil {
		return "", fmt.Errorf("resolving destination: %w", err)
	}

	var markerDir string
	for _, entry := range zr.File {
		target, err := safeJoin(root, entry.Name)
		if err != nil {
			return "", err
		}

		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return "", fmt.Errorf("creating %s: %w", entry.Name, err)
			}
			continue
		}
		if err := writeEntry(entry, target); err != nil {
			return "", err
		}
		if filepath.Base(target) == databaseMarker {
			markerDir = filepath.Dir(target)
		}
	}

	if markerDir == "" {
		return "", fmt.Errorf("%s contains no %s", zipPath, databaseMarker)
	}
	return markerDir, nil
}

func writeEntry(entry *zip.File, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("creating directory for %s: %w", entry.Name, err)
	}

	src, err := entry.Open()
	if err != nil {
		return fmt.Errorf("opening %s: %w", entry.Name, err)
	}
	defer src.Close()

	dst, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("creating %s: %w", entry.Name, err)
	}

	_, copyErr := io.Copy(dst, src)
	// Close is where a buffered write finally reports failure, so discarding it would let a
	// truncated file out of an extraction that returned success. The copy error wins when both
	// fail, because it says what went wrong first.
	closeErr := dst.Close()
	if copyErr != nil {
		return fmt.Errorf("extracting %s: %w", entry.Name, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("writing %s: %w", entry.Name, closeErr)
	}
	return nil
}

// safeJoin resolves an archive entry name under root, rejecting anything that escapes it.
//
// filepath.IsLocal rather than a prefix check: it decides per platform, so it also catches a
// Windows reserved device name and a drive-relative path, and it is a guard CodeQL can see
// holding -- the prefix check it replaced let `target == root` through as a second way past.
func safeJoin(root, name string) (string, error) {
	entry := filepath.FromSlash(name)
	if !filepath.IsLocal(entry) {
		return "", fmt.Errorf("archive entry %q escapes the destination directory", name)
	}
	return filepath.Join(root, entry), nil
}
