// Package childenv decides what of ABOM's own environment a process it starts may inherit.
package childenv

import (
	"slices"
	"strings"
)

// GitHubTokens are where gh, git and the Copilot CLI look for a GitHub credential.
var GitHubTokens = []string{
	"COPILOT_GITHUB_TOKEN", "COPILOT_SDK_AUTH_TOKEN", "GH_TOKEN", "GITHUB_TOKEN",
	"GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
}

// named carry a credential without their names saying so: the database, its password file, the
// decision key, and the relay channel that reads every delivery.
var named = []string{
	"DATABASE_URL", "ABOM_DB", "ABOM_READ_REPLICA", "ABOM_AUTHZ_KMS_KEY", "PGPASSFILE", "ABOM_EVENTS_RELAY",
}

// otlp is where an OTLP exporter reads its settings, each for every signal or one, such as
// OTEL_EXPORTER_OTLP_HEADERS and OTEL_EXPORTER_OTLP_TRACES_HEADERS; otlpSecrets are those settings that
// carry a collector's credentials, or lead to one: its headers, and its client key's file.
const otlp = "OTEL_EXPORTER_OTLP_"

var otlpSecrets = []string{"HEADERS", "CLIENT_KEY"}

// parts mark a name that carries, or leads to, a credential, whatever else it is called.
var parts = []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "PRIVATE_KEY", "ASKPASS", "AUTH"}

// Credential reports whether the variable called name carries, or leads to, a credential.
func Credential(name string) bool {
	upper := strings.ToUpper(name)
	return strings.HasPrefix(upper, "AWS_") || slices.Contains(named, upper) ||
		slices.ContainsFunc(parts, func(p string) bool { return strings.Contains(upper, p) }) ||
		(strings.HasPrefix(upper, otlp) &&
			slices.ContainsFunc(otlpSecrets, func(s string) bool { return strings.HasSuffix(upper, "_"+s) }))
}

// Without is env less every credential, except the variables keep names.
func Without(env []string, keep ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !Credential(name) || slices.ContainsFunc(keep, func(k string) bool { return strings.EqualFold(k, name) }) {
			out = append(out, kv)
		}
	}
	return out
}
