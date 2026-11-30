package audit

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizationKeepsValidBoundedJSONWithoutSourceOrCredentials(t *testing.T) {
	body := Detail(map[string]any{
		"args": map[string]any{"token": "credential-canary", "url": "https://user:password@example.com/a?token=url-canary",
			"file_text": "source-canary", "path": "/Users/operator/private/query.ql"},
		"result": strings.Repeat("字", 20000),
	})
	if !json.Valid([]byte(body)) || len(body) > MaxDetail {
		t.Fatalf("invalid or oversized detail: %d", len(body))
	}
	for _, secret := range []string{"credential-canary", "url-canary", "source-canary", "password", "/Users/operator"} {
		if strings.Contains(body, secret) {
			t.Errorf("leaked %s", secret)
		}
	}
	if !strings.Contains(body, "omitted") || !strings.Contains(body, "truncated") {
		t.Fatalf("missing coverage markers: %s", body)
	}
}

// A long reason keeps where it began and how it ended: CodeQL prints what it was doing first and
// why it failed last, so cutting the end drops the cause.
func TestAClippedReasonKeepsItsHeadAndItsTail(t *testing.T) {
	cause := "A fatal error occurred: Evaluator heap must be at least 384.00 MiB"
	long := "Initializing database at /tmp/db.\n" + strings.Repeat("Running build command: é\n", 100) + cause
	got := Clip(long, 300)
	if !strings.HasPrefix(got, "Initializing database") || !strings.HasSuffix(got, cause) {
		t.Errorf("clipped reason lost its head or its tail: %q", got)
	}
	if len(got) > 300 || !utf8.ValidString(got) || !strings.Contains(got, "…") {
		t.Errorf("clipped reason is %d bytes, valid UTF-8 %v, marked %v: %q", len(got), utf8.ValidString(got),
			strings.Contains(got, "…"), got)
	}
	if short := "short reason"; Clip(short, 300) != short {
		t.Errorf("a reason within the bound changed: %q", Clip(short, 300))
	}
}
