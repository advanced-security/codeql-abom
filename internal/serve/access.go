package serve

import (
	"context"
	"net/http"
	"time"

	"github.com/advanced-security/codeql-abom/internal/access"
	"github.com/advanced-security/codeql-abom/internal/authz"
)

// Access is how people sign in: *access.Authenticator in production.
type Access interface {
	User(*http.Request) (access.User, bool)
	// Page says where signing in stands for a browser with no session, and offers to sign in.
	Page(http.ResponseWriter, *http.Request)
	Login(http.ResponseWriter, *http.Request)
	Callback(http.ResponseWriter, *http.Request)
	Logout(http.ResponseWriter, *http.Request)
	// Activity records that the person did something, which is what keeps a session from ending idle.
	Activity(http.ResponseWriter, *http.Request)
	// Ended says why the session a refused request presents ended; empty when it presents none.
	Ended(*http.Request) string
	// Idle is how long the request's session has before it ends unused, and the whole of that limit.
	Idle(*http.Request) (left, limit time.Duration)
}

type userKey struct{}

func withUser(ctx context.Context, u access.User) context.Context {
	return context.WithValue(ctx, userKey{}, u)
}

// actor is who did what a request asks: the person signed in, or without sign-in the GitHub identity
// this server verified itself; empty when neither is known. A name the request carries is never
// taken, since anything able to send one could claim to be anybody.
func (s *Server) actor(r *http.Request) string {
	if u, ok := userOf(r.Context()); ok {
		return u.Called()
	}
	verified, err := s.Store.Accounts()
	if err != nil {
		return ""
	}
	return verified.Login
}

func userOf(ctx context.Context) (access.User, bool) {
	u, ok := ctx.Value(userKey{}).(access.User)
	return u, ok
}

type meView struct {
	// Mode is "local", the single operator at this machine, or "signed-in".
	Mode string       `json:"mode"`
	User *access.User `json:"user"`
	// May names the operations the person's role allows, which the interface offers, and Needs the
	// role each operation needs, so a control not offered can say which one it waits for.
	May   []string          `json:"may"`
	Needs map[string]string `json:"needs"`
	// Words says what each operation lets someone do, and Ranks orders the roles, so the interface
	// keeps no copy of the registry.
	Words map[string]string `json:"words"`
	Ranks map[string]int    `json:"ranks"`
	// Idle is how long the session has before it ends unused, so the interface can ask whether
	// anybody is still there first; absent without a session.
	Idle *idleView `json:"idle,omitempty"`
}

// idleView is a session's time before it ends unused, and the whole of the idle limit, in seconds.
type idleView struct {
	LeftSeconds  int `json:"leftSeconds"`
	LimitSeconds int `json:"limitSeconds"`
}

// me says who is asking and what they may do, so a control the role does not allow is explained
// rather than offered and refused.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	out := meView{Mode: "local", May: []string{}, Needs: map[string]string{}, Words: map[string]string{},
		Ranks: map[string]int{}}
	for _, role := range []string{authz.RoleViewer, authz.RoleAnalyst, authz.RoleOperator, authz.RoleAdmin} {
		out.Ranks[role] = authz.Rank(role)
	}
	u, signed := userOf(r.Context())
	if signed {
		out.Mode, out.User = "signed-in", &u
		if left, limit := s.Access.Idle(r); limit > 0 {
			out.Idle = &idleView{LeftSeconds: int(left / time.Second), LimitSeconds: int(limit / time.Second)}
		}
	}
	for _, op := range authz.Operations() {
		out.Needs[op.Name], out.Words[op.Name] = op.Role, op.Words
		if !signed || op.Permits(u.Role) {
			out.May = append(out.May, op.Name)
		}
	}
	writeJSON(w, out, nil)
}
