package serve

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// pprof serves goroutine stacks and heap contents, so it is there exactly when you ask for it.
func TestDiagnosticsAnswerOnlyWhenTheFlagIsSet(t *testing.T) {
	for _, on := range []bool{false, true} {
		srv, _ := newServer(t)
		srv.Diagnostics = on
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, localRequest(http.MethodGet, "/debug/pprof/", nil))
		want := http.StatusNotFound
		if on {
			want = http.StatusOK
		}
		if rec.Code != want {
			t.Errorf("/debug/pprof/ with diagnostics=%v answered %d, want %d", on, rec.Code, want)
		}
	}
}
