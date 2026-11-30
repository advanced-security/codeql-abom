package main

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/advanced-security/codeql-abom/internal/audit"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// commandDecision is how one command is decided: as an operation, recorded before it changes
// anything, or not by itself, for the reason given.
type commandDecision struct {
	op     string
	exempt string
}

// commandDecisions classifies every command. TestEveryCommandIsDecidedOrSaysWhyNot fails a command
// added without a row, and TestEveryDecidingCommandAsksForItsDecision one that skips its call.
var commandDecisions = map[string]commandDecision{
	"discover":    {op: authz.OpDiscoveryControl},
	"build":       {op: authz.OpDiscoveryControl},
	"expand-all":  {op: authz.OpDiscoveryControl},
	"refresh":     {op: authz.OpDiscoveryControl},
	"closure":     {op: authz.OpDiscoveryControl},
	"branches":    {op: authz.OpDiscoveryControl},
	"accounts":    {op: authz.OpVerifyIdentity},
	"own":         {op: authz.OpDeclareScope},
	"prune":       {op: authz.OpPrune},
	"verify-lock": {op: authz.OpLockVerify},
	"audit":       {op: authz.OpConfigure},

	"report":        {exempt: "reads only"},
	"bom":           {exempt: "reads only"},
	"stale":         {exempt: "reads only"},
	"version":       {exempt: "reads only"},
	"serve":         {exempt: "decides each control it serves"},
	"code-scanning": {exempt: "asks the running server, which decides each change"},
	"check":         {exempt: "compares on copies of the database and writes only its own report"},
	"demo":          {exempt: "a Demo database is practice data no declaration or analysis depends on"},
	"selfcheck":     {exempt: "analyzes a source tree and writes no database"},
	"serialize-mcp": {exempt: "relays tool calls for a session the server decided"},
	"app": {exempt: "manages the read-only App's own credentials through GitHub, which records them; " +
		"ABOM decides nothing with them"},
}

type commandEvidence struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// openDecided opens and migrates the database at dbPath for the command name, and records the
// decision to run it with args before anything acts. Migrating first also builds any index the
// schema has gained since this database was made.
func openDecided(ctx context.Context, name string, args []string, dbPath string, opts store.Options) (store.Backend, error) {
	s, err := store.OpenBackend(dbPath, opts)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", store.DatabaseLabel(dbPath), err)
	}
	if err := s.Migrate(); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("migrating %s: %w", store.DatabaseLabel(dbPath), err)
	}
	if _, err := decideCommand(ctx, s, name, args); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// decideCommand signs and logs the decision to act on a command before it changes anything, and
// returns it for a decision the command then makes to cite. A decision that cannot be recorded is a
// command not run.
func decideCommand(ctx context.Context, s store.Backend, name string, args []string) (authz.Decision, error) {
	d, ok := commandDecisions[name]
	if !ok || d.op == "" {
		return authz.Decision{}, fmt.Errorf("%s: not a command that is decided", name)
	}
	if args == nil {
		args = []string{}
	}
	decision, err := s.Decide(ctx, authz.Request{Operation: d.op,
		Principal: commandLine(),
		Subject:   authz.CommandSubject(name), Evidence: commandEvidence{Command: name, Args: redactArgs(args)}, Allow: true})
	if err != nil {
		return authz.Decision{}, fmt.Errorf("%s: the decision to act could not be recorded, so nothing was done: %w", name, err)
	}
	return decision, nil
}

// commandLine is who runs a command: whoever is at this machine's command line.
func commandLine() authz.Principal { return authz.Local("command line") }

// redacted stands in for anything that could sign in somewhere by itself. The log cannot be edited
// and every viewer reads it, so a credential reaching it would be published for good.
const redacted = "REDACTED"

var secretFlag = regexp.MustCompile(`(?i)secret|token|passw(or)?d|private-key`)

// redactArgs keeps what a command was given readable, and drops the value of any flag named as a
// secret, whoever any URL names before its host, and anything else that reads as a credential.
func redactArgs(args []string) []string {
	out := make([]string, 0, len(args))
	hideNext := false
	for _, a := range args {
		flag := strings.HasPrefix(a, "-")
		switch name, value, assigned := strings.Cut(a, "="); {
		case hideNext && !flag:
			out = append(out, redacted)
		case flag && assigned && secretFlag.MatchString(name):
			out = append(out, name+"="+redacted)
		case flag && assigned:
			out = append(out, name+"="+scrub(value))
		default:
			out = append(out, scrub(a))
		}
		hideNext = flag && !strings.Contains(a, "=") && secretFlag.MatchString(a)
	}
	return out
}

func scrub(v string) string {
	if strings.Contains(v, "://") {
		if u, err := url.Parse(v); err == nil && u.User != nil {
			u.User = url.User(redacted)
			v = u.String()
		}
	}
	return audit.Credentials(v)
}
