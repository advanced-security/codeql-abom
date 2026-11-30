package main

import (
	"flag"
	"os"
	"strings"
)

// The environment keeps a PostgreSQL URL's password out of process listings.
func databaseFlag(fs *flag.FlagSet) *string {
	return envFlag(fs, "db", "ABOM_DB",
		"SQLite database path or PostgreSQL URL (required; defaults to ABOM_DB)")
}

// envFlag is a string flag the environment variable env supplies when it is not given. The value is
// assigned after the flag is defined, so -h never prints it as the default: a URL carries its
// password, and help is pasted into issues.
func envFlag(fs *flag.FlagSet, name, env, usage string) *string {
	value := fs.String(name, "", usage)
	*value = os.Getenv(env)
	return value
}

// splitList is the non-empty items of a comma-separated flag: an empty entry would otherwise name
// the empty host, repository or account.
func splitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
