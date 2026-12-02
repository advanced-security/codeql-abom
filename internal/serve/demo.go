package serve

import (
	"net/http"
	"strings"
)

// Instance modes the interface distinguishes.
const (
	ModeNormal = "normal"
	ModeDemo   = "demo"
)

// Instance is what this server is, fixed at startup, for the interface to say so plainly. It names
// no path, address or credential.
type Instance struct {
	Mode     string `json:"mode"`
	Dataset  string `json:"dataset,omitempty"`
	Scenario string `json:"scenario,omitempty"`
	// Authoring is "copilot" when sessions run through Copilot, "unavailable" with the reason beside it.
	Authoring       string `json:"authoring,omitempty"`
	AuthoringReason string `json:"authoringReason,omitempty"`
	// Repositories is "simulated" in a Demo: fictional repositories served from loopback.
	Repositories string `json:"repositories,omitempty"`
	// Practitioner is who a Demo's reader is, a fictional administrator of every fictional account.
	Practitioner string `json:"practitioner,omitempty"`
	// People are the fictional people a Demo's history was made by, each in the role they held.
	People []Person `json:"people,omitempty"`
}

// Person is one fictional person in a Demo's history.
type Person struct {
	Username string `json:"username"`
	Name     string `json:"name"`
	Role     string `json:"role"`
}

func (s *Server) instance(w http.ResponseWriter, _ *http.Request) {
	out := s.Instance
	if out.Mode == "" {
		out.Mode = ModeNormal
	}
	writeJSON(w, out, nil)
}

func refuseInDemo(w http.ResponseWriter, message string) {
	w.Header().Set("X-Abom-Refused-By", "demo")
	writeError(w, http.StatusForbidden, message)
}

// allowedHost admits a name the operator listed exactly, such as the one a Codespace forwards.
func (s *Server) allowedHost(host string) bool {
	for _, h := range s.AllowedHosts {
		if h != "" && strings.EqualFold(h, host) {
			return true
		}
	}
	return false
}
