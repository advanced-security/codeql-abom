package harness

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	copilot "github.com/github/copilot-sdk/go"
	"github.com/github/copilot-sdk/go/rpc"

	"github.com/advanced-security/codeql-abom/internal/childenv"
)

func aCopilot() *Copilot {
	return &Copilot{
		CLI:     "/opt/copilot/bin/copilot",
		Model:   "claude-opus-5",
		QLMCP:   []string{"/opt/ql-mcp/bin/codeql-development-mcp-server", "--quiet"},
		CodeQL:  "/opt/codeql/codeql",
		Packs:   []string{"/repo/ql", "/repo/.abom/ql/custom"},
		Credits: 25,
	}
}

func aSetup(t *testing.T) Setup {
	t.Helper()
	g, _, p := newGate(t)
	return Setup{
		Home:      filepath.Join(p.root, "session-1", "copilot"),
		Scratch:   filepath.Join(p.root, "session-1", "ql-mcp"),
		Workspace: p.ws,
		Prompt:    "work the request",
		Rules:     "the rules",
		Gate:      g,
		Tools: []copilot.Tool{{Name: ToolCatalog, SkipPermission: true},
			{Name: ToolTarget, SkipPermission: true}},
	}
}

// The CLI offers every built-in tool unless told otherwise, the shell among them, and loads its own
// GitHub MCP server into every session: an allow list is the only list that cannot miss one.
func TestASessionIsOfferedOnlyTheLoopsTools(t *testing.T) {
	cfg := aCopilot().config(aSetup(t))

	want := []string{"builtin:apply_patch", "builtin:create", "builtin:edit", "builtin:glob", "builtin:grep",
		"builtin:rg", "builtin:view", "custom:" + ToolCatalog, "custom:" + ToolTarget}
	for _, name := range loopNames() {
		want = append(want, "mcp:"+Server+"-"+name)
	}
	got := slices.Clone(cfg.AvailableTools)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("offered %v\nwant    %v", got, want)
	}
	if !slices.Contains(cfg.DisabledMCPServers, "github-mcp-server") {
		t.Errorf("the CLI's own GitHub server is not disabled: %v", cfg.DisabledMCPServers)
	}
	if len(cfg.MCPServers) != 1 {
		t.Errorf("servers %v, want ql-mcp alone", cfg.MCPServers)
	}
	for _, name := range loopNames() {
		if slices.Contains([]string{"create_codeql_query", "codeql_pack_install"}, name) {
			t.Errorf("%s is offered", name)
		}
	}
}

// A drafting session reads what ABOM hands it and nothing else, so it is offered no file tool, no
// shell and no MCP server, and keeps the GitHub server off like any other.
func TestASealedSessionIsOfferedABOMsToolsAlone(t *testing.T) {
	setup := aSetup(t)
	setup.Sealed = true
	setup.Tools = []copilot.Tool{{Name: ToolResults, SkipPermission: true}, {Name: ToolDraft, SkipPermission: true}}
	cfg := aCopilot().config(setup)

	got := slices.Clone(cfg.AvailableTools)
	slices.Sort(got)
	if want := []string{"custom:" + ToolDraft, "custom:" + ToolResults}; !slices.Equal(got, want) {
		t.Errorf("offered %v, want %v", got, want)
	}
	if len(cfg.MCPServers) != 0 || !slices.Contains(cfg.DisabledMCPServers, "github-mcp-server") {
		t.Errorf("servers %v, disabled %v", cfg.MCPServers, cfg.DisabledMCPServers)
	}
}

// ql-mcp is started behind ABOM's relay, which hands it one tool call at a time; the command line
// that starts ql-mcp itself is unchanged after it.
func TestQLMCPIsStartedBehindTheRelayThatHandsItOneCallAtATime(t *testing.T) {
	c := aCopilot()
	c.Serial = []string{"/opt/abom/codeql-abom", "serialize-mcp", "--"}
	server, ok := c.config(aSetup(t)).MCPServers[Server].(copilot.MCPStdioServerConfig)
	if !ok {
		t.Fatal("ql-mcp is not a stdio server")
	}
	want := []string{"serialize-mcp", "--", "/opt/ql-mcp/bin/codeql-development-mcp-server", "--quiet"}
	if server.Command != "/opt/abom/codeql-abom" || !slices.Equal(server.Args, want) {
		t.Errorf("ql-mcp starts as %s %v, want /opt/abom/codeql-abom %v", server.Command, server.Args, want)
	}
}

// ql-mcp runs the CLI itself and knows nothing of ABOM's search path, so ABOM provides the
// workspace manifest it needs.
func TestQLMCPResolvesPacksAndWritesScratchWhereABOMSays(t *testing.T) {
	s := aSetup(t)
	cfg := aCopilot().config(s)
	server, ok := cfg.MCPServers[Server].(copilot.MCPStdioServerConfig)
	if !ok {
		t.Fatalf("ql-mcp is not a stdio server: %#v", cfg.MCPServers[Server])
	}
	if server.Command != "/opt/ql-mcp/bin/codeql-development-mcp-server" ||
		!slices.Equal(server.Args, []string{"--quiet"}) {
		t.Errorf("ql-mcp starts as %s %v", server.Command, server.Args)
	}
	if !slices.Equal(server.Tools, loopNames()) {
		t.Errorf("ql-mcp offers %v, want the loop's %v", server.Tools, loopNames())
	}
	for key, want := range map[string]string{
		"CODEQL_ADDITIONAL_PACKS": strings.Join([]string{"/repo/ql", "/repo/.abom/ql/custom"},
			string(filepath.ListSeparator)),
		"CODEQL_PATH":          "/opt/codeql/codeql",
		"CODEQL_MCP_WORKSPACE": s.Workspace,
		"CODEQL_MCP_TMP_DIR":   filepath.Join(s.Scratch, "tmp"),
		"CODEQL_QUERY_LOG_DIR": filepath.Join(s.Scratch, "query-logs"),
	} {
		if got := server.Env[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

// The CLI hands every MCP server it starts its own environment, the session's token among it, and a
// name given in the server's configuration wins. So ql-mcp, and every CodeQL it runs, is given each
// GitHub credential blank: it needs none, and what it runs reads what the agent wrote.
func TestQLMCPHoldsNoGitHubCredential(t *testing.T) {
	server, ok := aCopilot().config(aSetup(t)).MCPServers[Server].(copilot.MCPStdioServerConfig)
	if !ok {
		t.Fatal("ql-mcp is not a stdio server")
	}
	for _, name := range childenv.GitHubTokens {
		if value, given := server.Env[name]; !given || value != "" {
			t.Errorf("ql-mcp is given %s as %q (given: %v), want it blank", name, value, given)
		}
	}
}

// In a cluster the CLI serves from the agent's container, an image of its own whose PATH holds ql-mcp
// and Node, which the worker's does not; it starts ql-mcp with its own environment and the names the
// worker's configuration gives over it. So the worker names neither PATH nor HOME for a CLI beside
// it, and gives blank every secret that container holds, the token admitting a client to the CLI among
// them. Beside this process, the CLI's environment is this process's, and both are named.
func TestQLMCPRunsInTheEnvironmentOfTheCLIThatStartsIt(t *testing.T) {
	t.Setenv("PATH", "/opt/codeql:/usr/bin:/bin")
	t.Setenv("HOME", "/home/worker")
	agent := map[string]string{
		"PATH": "/opt/authoring/node_modules/.bin:/opt/node/bin:/opt/codeql:/usr/bin:/bin", "HOME": "/home/abom",
		"COPILOT_SDK_AUTH_TOKEN": "ghs_the_sessions", "COPILOT_CONNECTION_TOKEN": "admits-a-client",
		"HTTPS_PROXY": "http://abom-egress-proxy:3128", "XDG_CACHE_HOME": "/tmp/cache",
	}
	remote := aCopilot()
	remote.CLI, remote.Remote = "", &RemoteCLI{URL: "127.0.0.1:7777", Token: "admits-a-client"}
	local := map[string]string{"PATH": "/opt/codeql:/usr/bin:/bin", "HOME": "/home/worker"}
	for name, c := range map[string]struct {
		copilot *Copilot
		cli     map[string]string
		path    string
		home    string
	}{
		"beside the session": {remote, agent, agent["PATH"], "/home/abom"},
		"in this process":    {aCopilot(), local, local["PATH"], "/home/worker"},
	} {
		server, ok := c.copilot.config(aSetup(t)).MCPServers[Server].(copilot.MCPStdioServerConfig)
		if !ok {
			t.Fatalf("%s: ql-mcp is not a stdio server", name)
		}
		started := maps.Clone(c.cli)
		maps.Copy(started, server.Env)
		if started["PATH"] != c.path || started["HOME"] != c.home {
			t.Errorf("%s: ql-mcp starts with PATH %q and HOME %q, want %q and %q", name, started["PATH"],
				started["HOME"], c.path, c.home)
		}
		for _, secret := range CLISecrets {
			if started[secret] != "" {
				t.Errorf("%s: ql-mcp is handed %s", name, secret)
			}
		}
	}
}

// Everything the CLI would otherwise read from the machine or keep between sessions is off: the
// agent's instructions are ABOM's, and nothing it learns outlives the session.
func TestASessionReadsNoInstructionsAndKeepsNothing(t *testing.T) {
	s := aSetup(t)
	cfg := aCopilot().config(s)
	theRuntimeReadsAndKeepsNothing(t, cfg)
	if cfg.WorkingDirectory != s.Workspace || cfg.Model != "claude-opus-5" {
		t.Errorf("works in %s with %s", cfg.WorkingDirectory, cfg.Model)
	}
	if cfg.SystemMessage == nil || cfg.SystemMessage.Mode != "append" || cfg.SystemMessage.Content != "the rules" {
		t.Errorf("system message %+v, want the rules appended to the SDK's own", cfg.SystemMessage)
	}
	if cfg.OnPermissionRequest == nil || cfg.Hooks == nil || cfg.Hooks.OnPreToolUse == nil {
		t.Error("the gate is not wired")
	}
	if cfg.SessionLimits == nil || cfg.SessionLimits.MaxAiCredits == nil || *cfg.SessionLimits.MaxAiCredits != 25 {
		t.Errorf("credits %+v, want the configured 25", cfg.SessionLimits)
	}
}

// theRuntimeReadsAndKeepsNothing fails for each way the CLI could read the machine or keep anything between sessions.
func theRuntimeReadsAndKeepsNothing(t *testing.T, cfg *copilot.SessionConfig) {
	t.Helper()
	off := map[string]*bool{
		"config discovery":   cfg.EnableConfigDiscovery,
		"skills":             cfg.EnableSkills,
		"file hooks":         cfg.EnableFileHooks,
		"the session store":  cfg.EnableSessionStore,
		"host git":           cfg.EnableHostGitOperations,
		"on-demand guidance": cfg.EnableOnDemandInstructionDiscovery,
	}
	for what, v := range off {
		if v == nil || *v {
			t.Errorf("%s is not turned off", what)
		}
	}
	if cfg.SkipCustomInstructions == nil || !*cfg.SkipCustomInstructions {
		t.Error("custom instructions are read")
	}
	if cfg.Memory == nil || cfg.Memory.Enabled {
		t.Error("memory is on")
	}
	if cfg.InfiniteSessions == nil || cfg.InfiniteSessions.Enabled == nil || *cfg.InfiniteSessions.Enabled {
		t.Error("infinite sessions are on")
	}
}

func TestNoCreditLimitIsSetWhereNoneWasConfigured(t *testing.T) {
	c := aCopilot()
	c.Credits = 0
	if cfg := c.config(aSetup(t)); cfg.SessionLimits != nil {
		t.Errorf("limits %+v", cfg.SessionLimits)
	}
}

// The runtime holds the model call that would spend past the limit until it is told whether to
// spend more. The limit is the operator's to raise, never the session's, so ABOM always declines.
func TestASessionAtItsCreditLimitDeclinesToSpendMoreAndRemembersWhatItSpent(t *testing.T) {
	answered := make(chan rpc.UIHandlePendingSessionLimitsExhaustedRequest, 2)
	limit := &creditLimit{answer: func(r rpc.UIHandlePendingSessionLimitsExhaustedRequest) { answered <- r }}
	limit.observe(copilot.SessionEvent{Data: &copilot.AssistantMessageData{Content: "working"}})
	if err := limit.reached(); err != nil {
		t.Fatalf("a message read as the limit: %v", err)
	}
	limit.observe(copilot.SessionEvent{Data: &copilot.SessionLimitsExhaustedRequestedData{
		RequestID: "r1", MaxAiCredits: 30, UsedAiCredits: 31.810175}})
	select {
	case r := <-answered:
		if r.RequestID != "r1" || r.Response.Action != rpc.UISessionLimitsExhaustedResponseActionCancel {
			t.Errorf("answered %+v, want r1 declined", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held model call was never answered")
	}
	var spent *CreditLimitError
	if err := limit.reached(); !errors.As(err, &spent) || spent.Limit != 30 || spent.Spent != 31.810175 {
		t.Errorf("remembered %v", err)
	}
}

// Copilot CLI may deliver the limit request while the session is still being created. Answering it
// must wait for the session without holding up event delivery, or creating the session could wait
// on an event handler that is itself waiting on the session.
func TestALimitRequestBeforeTheSessionExistsDoesNotHoldUpEventDelivery(t *testing.T) {
	ready := make(chan struct{})
	answered := make(chan struct{})
	limit := &creditLimit{answer: func(rpc.UIHandlePendingSessionLimitsExhaustedRequest) {
		<-ready
		close(answered)
	}}
	delivered := make(chan struct{})
	go func() {
		limit.observe(copilot.SessionEvent{Data: &copilot.SessionLimitsExhaustedRequestedData{
			RequestID: "r1", MaxAiCredits: 30, UsedAiCredits: 31}})
		close(delivered)
	}()
	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("event delivery waited on a session that did not yet exist")
	}
	if limit.reached() == nil {
		t.Error("the limit was not remembered before the session existed")
	}
	close(ready)
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("the request was never answered once the session existed")
	}
}

// Copilot CLI 1.0.88 asks nothing of a session like this one: it blocks the model call, says so in
// a limits status the SDK does not type, and fails the turn. The payload is the one it emitted.
func TestASessionTheRuntimeBlockedAtItsCreditLimitRemembersWhatItSpent(t *testing.T) {
	limit := &creditLimit{answer: func(r rpc.UIHandlePendingSessionLimitsExhaustedRequest) {
		t.Errorf("answered %+v, which nothing asked", r)
	}}
	limit.observe(copilot.SessionEvent{Data: &copilot.RawSessionEventData{
		EventType: "model.response_limits_status",
		Raw: json.RawMessage(`{"kind":"response_limits_status","turn":0.0,"status":{"aiCreditsUsed":33.07655,` +
			`"aiCreditsRemaining":0.0,"maxAiCredits":30.0,"isLimitsExhausted":false,"isFinalModelCall":true},` +
			`"state":"final","message":"This is the session's last model call."}`),
	}})
	if err := limit.reached(); err != nil {
		t.Fatalf("a status that is not exhausted read as the limit: %v", err)
	}
	limit.observe(copilot.SessionEvent{Data: &copilot.RawSessionEventData{
		EventType: "model.response_limits_status",
		Raw: json.RawMessage(`{"kind":"response_limits_status","turn":0.0,"status":{"aiCreditsUsed":33.07655,` +
			`"aiCreditsRemaining":0.0,"maxAiCredits":30.0,"isLimitsExhausted":true,"isFinalModelCall":false},` +
			`"state":"blocked","message":"Session limit reached. Increase or unset the session limit to continue."}`),
	}})
	var spent *CreditLimitError
	if err := limit.reached(); !errors.As(err, &spent) || spent.Limit != 30 || spent.Spent != 33.07655 {
		t.Errorf("remembered %v", err)
	}
}

// In a cluster the CLI already serves in the session pod's agent container, which alone holds the
// session's token: the harness connects to it with the pod's connection token, and starts and
// authenticates nothing itself.
func TestASessionReachesACLIServingBesideIt(t *testing.T) {
	c := aCopilot()
	c.CLI, c.Token, c.Mint = "", nil, nil
	c.Remote = &RemoteCLI{URL: "127.0.0.1:7777", Token: "pod-secret"}
	opts := c.clientOptions(aSetup(t), "")
	conn, ok := opts.Connection.(copilot.URIConnection)
	if !ok || conn.URL != "127.0.0.1:7777" || conn.ConnectionToken != "pod-secret" {
		t.Errorf("the session connects over %#v", opts.Connection)
	}
	if opts.GitHubToken != "" || opts.UseLoggedInUser != nil || opts.BaseDirectory != "" {
		t.Errorf("a session connecting to a CLI beside it authenticates it itself: %+v", opts)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Remote.URL = "127.0.0.1:1"
	if _, err := c.Run(ctx, aSetup(t)); errors.Is(err, ErrNoAgent) {
		t.Error("a session with a CLI beside it and no credential of its own was refused as having no agent")
	}
}
