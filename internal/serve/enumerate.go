package serve

import (
	"net/http"

	"github.com/advanced-security/codeql-abom/internal/enumerate"
)

// enumerate turns the declared scope into repositories.
//
// It writes the corpus and spends the operator's rate limit, so it is control-guarded like the
// rest, and it takes no request body: the declaration is the input, and accepting a list here
// would let a caller crawl accounts nobody declared.
func (s *Server) enumerate(w http.ResponseWriter, r *http.Request) {
	if s.Enumeration == nil {
		writeError(w, http.StatusServiceUnavailable,
			"this build cannot enumerate accounts, so an empty result here means untried, not empty")
		return
	}

	report, err := enumerate.Run(r.Context(), s.Enumeration(enumerate.Ask{}))
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, report, nil)
}
