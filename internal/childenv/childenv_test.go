package childenv

import (
	"slices"
	"testing"
)

// A child reads what a repository or a prompt put in front of it, so nothing that signs ABOM in
// anywhere reaches it, named for what it is or not; what a child needs to run stays.
func TestEveryCredentialIsKeptFromAChildAndNothingElse(t *testing.T) {
	env := []string{
		"GH_TOKEN=x", "COPILOT_SDK_AUTH_TOKEN=x", "ABOM_OIDC_CLIENT_SECRET=x", "PGPASSWORD=x", "PGPASSFILE=x",
		"DATABASE_URL=x", "ABOM_DB=x", "ABOM_AUTHZ_KMS_KEY=x", "AWS_REGION=x", "OTEL_EXPORTER_OTLP_HEADERS=x",
		"ABOM_EVENTS_RELAY=x", "GIT_ASKPASS=x", "SSH_AUTH_SOCK=x", "MY_PRIVATE_KEY=x", "DOCKER_CREDENTIAL=x",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS=x", "OTEL_EXPORTER_OTLP_METRICS_HEADERS=x",
		"OTEL_EXPORTER_OTLP_LOGS_HEADERS=x", "OTEL_EXPORTER_OTLP_CLIENT_KEY=x", "OTEL_EXPORTER_OTLP_TRACES_CLIENT_KEY=x",
		"PATH=/usr/bin", "HOME=/home/you", "HTTPS_PROXY=http://proxy", "LANG=C", "OTEL_EXPORTER_OTLP_ENDPOINT=x",
	}
	want := []string{"PATH=/usr/bin", "HOME=/home/you", "HTTPS_PROXY=http://proxy", "LANG=C", "OTEL_EXPORTER_OTLP_ENDPOINT=x"}
	if got := Without(env); !slices.Equal(got, want) {
		t.Errorf("a child inherits %q; want %q", got, want)
	}
	if got := Without(env, "gh_token"); !slices.Equal(got, append([]string{"GH_TOKEN=x"}, want...)) {
		t.Errorf("keeping GH_TOKEN, a child inherits %q", got)
	}
}
