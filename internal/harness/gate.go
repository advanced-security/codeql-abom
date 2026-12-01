package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/advanced-security/codeql-abom/internal/audit"
	"github.com/advanced-security/codeql-abom/internal/store"
	copilot "github.com/github/copilot-sdk/go"
	"github.com/github/copilot-sdk/go/rpc"
)

// Hooks an event comes from.
const (
	HookPreToolUse         = "pre-tool-use"
	HookPermission         = "permission"
	HookPostToolUse        = "post-tool-use"
	HookPostToolUseFailure = "post-tool-use-failure"
	HookSessionStart       = "session-start"
	HookSessionEnd         = "session-end"
	HookError              = "error"
	// HookServer and HookMessage are session events rather than hooks: an MCP server changing
	// state, and what the agent said.
	HookServer  = "mcp-server"
	HookMessage = "message"
	// HookArtifact is ABOM keeping something a call produced, such as a printed tree.
	HookArtifact = "artifact"
	// HookSpend is a model call's cost that could not be kept.
	HookSpend = "spend"
)

// What an event records: a decision before a call, or its outcome after.
const (
	DecisionAllowed   = "allowed"
	DecisionRefused   = "refused"
	DecisionSucceeded = "succeeded"
	DecisionFailed    = "failed"
	DecisionNoted     = "noted"
)

// maxDetail bounds what one event keeps of a call's arguments or result.
const maxDetail = 2000

// Event is one hook invocation as the timeline keeps it.
type Event struct {
	At       time.Time `json:"at"`
	Hook     string    `json:"hook"`
	Tool     string    `json:"tool"`
	Subject  string    `json:"subject"`
	Decision string    `json:"decision"`
	Step     string    `json:"step"`
	Reason   string    `json:"reason"`
	Detail   string    `json:"detail"`
	// Took is how long a call ran, from its approval to its result; zero when not measured.
	Took         time.Duration      `json:"-"`
	Source       string             `json:"source"`
	SourceID     string             `json:"sourceId"`
	QueryID      string             `json:"queryId"`
	QueryVersion string             `json:"queryVersion"`
	Capture      store.AuditCapture `json:"capture"`
}

// MarshalJSON writes Took in milliseconds, the unit every other duration in the API uses.
func (e Event) MarshalJSON() ([]byte, error) {
	type plain Event
	return json.Marshal(struct {
		plain
		TookMs int64 `json:"tookMs"`
	}{plain(e), e.Took.Milliseconds()})
}

// Flight is a ql-mcp call the gate approved whose result has not arrived: CodeQL running on the
// agent's behalf, outside ABOM's own runner.
type Flight struct {
	Tool    string    `json:"tool"`
	Subject string    `json:"subject"`
	Step    string    `json:"step"`
	Since   time.Time `json:"since"`
	CallID  string    `json:"callId"`
}

// Gate turns Bounds into a session's callbacks and records every invocation of them. No callback
// returns an error or lets a panic out: the SDK answers either to the CLI as a JSON-RPC fault and
// does not say what the CLI then does, so each one refuses instead.
type Gate struct {
	// Now stamps events.
	Now func() time.Time

	mu         sync.Mutex
	recordMu   sync.Mutex
	decisionMu sync.Mutex
	bounds     Bounds
	record     func(Event) error
	flights    []Flight

	// scratch is where ql-mcp prints, and keepPrinted keeps what it printed there.
	scratch     string
	keepPrinted func(Printed) (string, error)

	// keepSpend keeps what each model call cost.
	keepSpend func(Spend) error
	// keepModel records the model a session ran on, where the runtime offered another than asked.
	keepModel func(string) error
	// ranModels are the models the session's calls ran on, in the order each first ran.
	ranModels []string

	// call and request decide, as fields so a test can break them.
	call       func(Bounds, string, any) Verdict
	request    func(Bounds, rpc.PermissionRequest) Verdict
	fatal      error
	cancel     func()
	policy     *audit.Policy
	policyJSON string
	seen       map[string]bool
}

// NewGate decides by b, and keeps each event with record before the call it describes may run.
func NewGate(b Bounds, record func(Event) error) *Gate {
	return &Gate{Now: time.Now, bounds: b, record: record, call: Bounds.Call, request: Bounds.Request}
}

// Bind narrows the gate to one target. A session is about one query, so a second is refused.
func (g *Gate) Bind(query, tests string) error {
	g.decisionMu.Lock()
	defer g.decisionMu.Unlock()
	g.mu.Lock()
	if g.bounds.bound() {
		target := g.bounds.rel(g.bounds.query)
		g.mu.Unlock()
		return fmt.Errorf("this session is already about %s", target)
	}
	b, err := g.bounds.Bind(query, tests)
	if err != nil {
		g.mu.Unlock()
		return err
	}
	g.bounds = b
	g.mu.Unlock()
	return g.refreshPolicy()
}

// Bounds is what the gate decides by now.
func (g *Gate) Bounds() Bounds {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.bounds
}

// InFlight lists the ql-mcp calls under way, oldest first.
func (g *Gate) InFlight() []Flight {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.flights)
}

// Hooks wires the gate into a session.
func (g *Gate) Hooks() *copilot.SessionHooks {
	return &copilot.SessionHooks{
		OnPreToolUse:            g.PreToolUse,
		OnPostToolUse:           g.PostToolUse,
		OnPostToolUseFailure:    g.PostToolUseFailure,
		OnSessionStart:          g.SessionStart,
		OnSessionEnd:            g.SessionEnd,
		OnErrorOccurred:         g.ErrorOccurred,
		OnUserPromptSubmitted:   g.PromptSubmitted,
		OnUserPromptTransformed: g.PromptTransformed,
		OnAgentStop:             g.AgentStop,
		OnPreMCPToolCall:        g.PreMCP,
	}
}

// PreToolUse decides a call as the agent makes it. An allowed call returns no decision, so the
// typed permission request that follows is judged again with what the CLI says it will touch.
func (g *Gate) PreToolUse(in copilot.PreToolUseHookInput, _ copilot.HookInvocation) (
	out *copilot.PreToolUseHookOutput, err error) {
	g.decisionMu.Lock()
	defer g.decisionMu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			_ = g.fail(fmt.Errorf("pre-action callback panicked"))
			out, err = deny(fmt.Sprintf("the gate failed deciding this call, so it is refused: %v", r)), nil
		}
	}()
	b := g.Bounds()
	e := Event{At: in.Timestamp, Capture: store.AuditCapture{RuntimeSessionID: in.SessionID}, Hook: HookPreToolUse, Tool: in.ToolName, Subject: b.subject(in.ToolName, in.ToolArgs),
		Detail: detail(in.ToolArgs)}
	v := decide(func() Verdict { return g.call(b, in.ToolName, in.ToolArgs) })
	if err := g.keep(e, v); err != nil {
		return deny(unrecorded(err)), nil
	}
	if v.Allowed && v.Args != nil {
		return &copilot.PreToolUseHookOutput{ModifiedArgs: v.Args, AdditionalContext: v.Reason}, nil
	}
	if v.Allowed {
		return nil, nil
	}
	return deny(v.Reason), nil
}

// Permission decides a typed permission request, and marks an approved ql-mcp call as under way.
func (g *Gate) Permission(req copilot.PermissionRequest, invocation copilot.PermissionInvocation) (
	d rpc.PermissionDecision, err error) {
	g.decisionMu.Lock()
	defer g.decisionMu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			_ = g.fail(fmt.Errorf("permission callback panicked"))
			d, err = reject(fmt.Sprintf("the gate failed deciding this request, so it is refused: %v", r)), nil
		}
	}()
	b := g.Bounds()
	tool, subject, args := b.describe(req)
	var ids struct {
		ToolCallID string `json:"toolCallId"`
	}
	raw, _ := json.Marshal(req)
	_ = json.Unmarshal(raw, &ids)
	e := Event{Hook: HookPermission, Tool: tool, Subject: subject, Detail: detail(args),
		Capture: store.AuditCapture{RuntimeSessionID: invocation.SessionID, CallID: ids.ToolCallID}}
	v := decide(func() Verdict { return g.request(b, req) })
	if err := g.keep(e, v); err != nil {
		return reject(unrecorded(err)), nil
	}
	if !v.Allowed {
		return reject(v.Reason), nil
	}
	return &rpc.PermissionDecisionApproveOnce{}, nil
}

// PostToolUse records a call's result.
func (g *Gate) PostToolUse(in copilot.PostToolUseHookInput, _ copilot.HookInvocation) (
	out *copilot.PostToolUseHookOutput, err error) {
	defer func() {
		if r := recover(); r != nil {
			_ = g.fail(fmt.Errorf("post-action capture panicked"))
			out, err = nil, nil
		}
	}()
	g.land(Event{At: in.Timestamp, Hook: HookPostToolUse, Tool: in.ToolName, Decision: DecisionSucceeded,
		Capture: store.AuditCapture{RuntimeSessionID: in.SessionID}}, in.ToolArgs, resultText(in.ToolResult))
	if err := g.Err(); err != nil {
		return nil, err
	}
	if context := g.print(in.ToolName, in.ToolArgs, resultText(in.ToolResult)); context != "" {
		return &copilot.PostToolUseHookOutput{AdditionalContext: context}, nil
	}
	return nil, nil
}

// PostToolUseFailure records a call that ran and failed.
func (g *Gate) PostToolUseFailure(in copilot.PostToolUseFailureHookInput, _ copilot.HookInvocation) (
	out *copilot.PostToolUseFailureHookOutput, err error) {
	defer func() {
		if r := recover(); r != nil {
			_ = g.fail(fmt.Errorf("post-failure capture panicked"))
			out, err = nil, nil
		}
	}()
	g.land(Event{At: in.Timestamp, Hook: HookPostToolUseFailure, Tool: in.ToolName, Decision: DecisionFailed,
		Capture: store.AuditCapture{RuntimeSessionID: in.SessionID}}, in.ToolArgs, in.Error)
	return nil, nil
}

// SessionStart records how the session began.
func (g *Gate) SessionStart(in copilot.SessionStartHookInput, _ copilot.HookInvocation) (
	out *copilot.SessionStartHookOutput, err error) {
	defer func() {
		if r := recover(); r != nil {
			_ = g.fail(fmt.Errorf("session-start capture panicked"))
			out, err = nil, nil
		}
	}()
	_ = g.keep(Event{At: in.Timestamp, Capture: store.AuditCapture{RuntimeSessionID: in.SessionID},
		Hook: HookSessionStart, Tool: "session", Subject: in.Source}, Verdict{Allowed: true})
	return nil, nil
}

// SessionEnd records how the session ended; whatever was still under way ended with it.
func (g *Gate) SessionEnd(in copilot.SessionEndHookInput, _ copilot.HookInvocation) (
	out *copilot.SessionEndHookOutput, err error) {
	defer func() {
		if r := recover(); r != nil {
			_ = g.fail(fmt.Errorf("session-end capture panicked"))
			out, err = nil, nil
		}
	}()
	g.mu.Lock()
	g.flights = nil
	g.mu.Unlock()
	text := in.FinalMessage
	if in.Error != "" {
		text = in.Error
	}
	_ = g.keep(Event{At: in.Timestamp, Capture: store.AuditCapture{RuntimeSessionID: in.SessionID},
		Hook: HookSessionEnd, Tool: "session", Subject: in.Reason, Detail: detail(map[string]any{"message": text})},
		Verdict{Allowed: true, Reason: in.Reason})
	return nil, nil
}

// ErrorOccurred records an error and aborts: nothing retries where nobody can see it.
func (g *Gate) ErrorOccurred(in copilot.ErrorOccurredHookInput, _ copilot.HookInvocation) (
	out *copilot.ErrorOccurredHookOutput, err error) {
	defer func() {
		if r := recover(); r != nil {
			_ = g.fail(fmt.Errorf("error capture panicked"))
			out, err = &copilot.ErrorOccurredHookOutput{ErrorHandling: "abort"}, nil
		}
	}()
	_ = g.keep(Event{At: in.Timestamp, Capture: store.AuditCapture{RuntimeSessionID: in.SessionID},
		Hook: HookError, Tool: in.ErrorContext, Detail: detail(map[string]any{"message": in.Error})},
		Verdict{Allowed: true, Reason: in.Error})
	return &copilot.ErrorOccurredHookOutput{ErrorHandling: "abort"}, nil
}

// Observe records the session events no hook sees: an MCP server's state, and what the agent said.
func (g *Gate) Observe(e copilot.SessionEvent) {
	defer func() {
		if recover() != nil {
			_ = g.fail(fmt.Errorf("SDK observation capture panicked"))
		}
	}()
	if e.ID != "" {
		g.mu.Lock()
		if g.seen == nil {
			g.seen = map[string]bool{}
		}
		seen := g.seen[e.ID]
		g.seen[e.ID] = true
		g.mu.Unlock()
		if seen {
			return
		}
	}
	event := Event{At: e.Timestamp, Source: "sdk", SourceID: e.ID, Decision: DecisionNoted}
	switch d := e.Data.(type) {
	case *copilot.SessionMCPServerStatusChangedData:
		var why string
		if d.Error != nil {
			why = *d.Error
		}
		event.Hook, event.Tool, event.Subject, event.Detail = HookServer, d.ServerName, string(d.Status), detail(map[string]any{"message": why})
	case *copilot.AssistantMessageData:
		if strings.TrimSpace(d.Content) != "" {
			event.Hook, event.Tool, event.Detail = HookMessage, "agent", detail(map[string]any{"message": d.Content})
		}
	case *copilot.AssistantUsageData:
		g.spent(d)
		return
	case *copilot.ToolExecutionStartData:
		event.Hook, event.Tool, event.Detail = "tool-start", d.ToolName, detail(d.Arguments)
		event.Subject = g.Bounds().subject(d.ToolName, d.Arguments)
		event.Capture.CallID = d.ToolCallID
		if d.ToolCallID != "" {
			g.mu.Lock()
			g.flights = append(g.flights, Flight{Tool: d.ToolName, Subject: event.Subject, CallID: d.ToolCallID, Since: g.Now()})
			g.mu.Unlock()
		}
	case *copilot.ToolExecutionCompleteData:
		g.finish(&event, d)
	case *copilot.SessionLimitsExhaustedRequestedData:
		event.Hook, event.Tool = "credit-limit", "session"
		event.Detail = detail(map[string]any{"maxAiCredits": d.MaxAiCredits, "usedAiCredits": d.UsedAiCredits, "outcome": "limit reported by runtime"})
	case *copilot.RawSessionEventData:
		if fields, ok := creditStatus(d); ok {
			event.Hook, event.Tool, event.Detail = "credit-status", "session", detail(fields)
		}
	default:
		if e.Data == nil {
			return
		}
		kind := string(e.Data.Type())
		if !slices.Contains([]string{"session.start", "session.resume", "session.shutdown", "session.error", "session.idle", "session.limits", "abort", "agent.interrupted"}, kind) {
			return
		}
		event.Hook, event.Tool = kind, "session"
	}
	if event.Hook != "" {
		_ = g.keep(event, Verdict{})
	}
}

// finish fills in a tool's outcome, with how long it ran when the gate saw it start.
func (g *Gate) finish(event *Event, d *copilot.ToolExecutionCompleteData) {
	event.Hook, event.Tool = "tool-complete", "runtime"
	event.Capture.CallID = d.ToolCallID
	event.Decision = DecisionFailed
	if d.Success {
		event.Decision = DecisionSucceeded
	}
	event.Detail = detail(map[string]any{"success": d.Success, "result": "[omitted: opaque tool result]"})
	g.mu.Lock()
	defer g.mu.Unlock()
	i := slices.IndexFunc(g.flights, func(f Flight) bool { return d.ToolCallID != "" && f.CallID == d.ToolCallID })
	if i >= 0 {
		f := g.flights[i]
		event.Tool, event.Subject, event.Took = f.Tool, f.Subject, g.Now().Sub(f.Since)
		g.flights = slices.Delete(g.flights, i, i+1)
	}
}

// creditStatus is the runtime's credit figures from a limits-status event, and false for any other.
func creditStatus(d *copilot.RawSessionEventData) (map[string]any, bool) {
	var status struct {
		Status map[string]any `json:"status"`
	}
	if d.EventType != "model.response_limits_status" || json.Unmarshal(d.Raw, &status) != nil {
		return nil, false
	}
	fields := map[string]any{}
	for _, key := range []string{"maxAiCredits", "aiCreditsUsed", "isLimitsExhausted"} {
		if value, ok := status.Status[key]; ok {
			fields[key] = value
		}
	}
	return fields, true
}

// Say records what ABOM told the agent, beside what the agent said.
func (g *Gate) Say(text string) {
	_ = g.keep(Event{Hook: HookMessage, Tool: "abom", Decision: DecisionNoted, Detail: clip(text)}, Verdict{})
}

// Spend is what one model call cost, each figure nil where the CLI did not report it.
type Spend struct {
	InputTokens  *int64
	OutputTokens *int64
	NanoAIU      *int64
}

// KeepSpend keeps each model call's cost as it arrives.
func (g *Gate) KeepSpend(keep func(Spend) error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.keepSpend = keep
}

// KeepModel records the model a session runs on when it is not the one configured.
func (g *Gate) KeepModel(keep func(string) error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.keepModel = keep
}

func (g *Gate) ranOn(model string) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	keep := g.keepModel
	g.mu.Unlock()
	if keep == nil {
		return nil
	}
	return keep(model)
}

// ranCall records a model a call ran on the first time it appears: auto is the runtime's choice, so
// only its calls say which models the session actually ran.
func (g *Gate) ranCall(model string) {
	g.mu.Lock()
	if model == "" || slices.Contains(g.ranModels, model) {
		g.mu.Unlock()
		return
	}
	g.ranModels = append(g.ranModels, model)
	ran := strings.Join(g.ranModels, ", ")
	g.mu.Unlock()
	if err := g.ranOn(ran); err != nil {
		_ = g.fail(fmt.Errorf("recording the session's model failed"))
	}
}

func (g *Gate) spent(d *copilot.AssistantUsageData) {
	g.ranCall(d.Model)
	g.mu.Lock()
	keep := g.keepSpend
	g.mu.Unlock()
	if keep == nil {
		return
	}
	s := Spend{InputTokens: d.InputTokens, OutputTokens: d.OutputTokens}
	if d.CopilotUsage != nil {
		nano := int64(math.Round(d.CopilotUsage.TotalNanoAiu))
		s.NanoAIU = &nano
	}
	if err := keep(s); err != nil {
		_ = g.fail(fmt.Errorf("recording session spend failed"))
	}
}

// land records a call's outcome, with how long it ran if the gate saw it approved.
func (g *Gate) land(e Event, args any, text string) {
	b := g.Bounds()
	e.Subject, e.Detail = b.subject(e.Tool, args), detail(map[string]any{"message": text})
	if e.Decision == DecisionSucceeded {
		e.Detail = detail(map[string]any{"result": map[string]any{"omitted": "opaque tool result; measured tests are separate evidence", "bytes": len(text), "sha256": audit.Digest([]byte(text))}})
	}
	e.Step = decide(func() Verdict { return g.call(b, e.Tool, args) }).Step
	_ = g.keep(e, Verdict{})
}

// keep stamps and records an event, taking its decision from v unless it already has an outcome.
func (g *Gate) keep(e Event, v Verdict) (err error) {
	defer func() {
		if recover() != nil {
			err = g.fail(errors.New("audit callback panicked"))
		}
	}()
	g.recordMu.Lock()
	defer g.recordMu.Unlock()
	if err := g.Err(); err != nil {
		return err
	}
	if e.Hook != "policy" {
		if err := g.refreshPolicyLocked(); err != nil {
			return err
		}
	}
	if e.At.IsZero() {
		e.At = g.Now()
	}
	if e.Decision == "" {
		e.Decision, e.Step, e.Reason = decisionOf(v), v.Step, v.Reason
		if e.Hook == HookSessionStart || e.Hook == HookSessionEnd || e.Hook == HookError {
			e.Decision = DecisionNoted
		}
	}
	if e.Source == "" {
		e.Source = "hook"
		if e.Hook == HookPermission {
			e.Source = "permission"
		}
		if e.Hook == HookArtifact || e.Hook == HookMessage && e.Tool == "abom" {
			e.Source = "abom"
		}
	}
	e.Capture.Version = audit.Version
	e.Capture.Correlation = "uncorrelated hook observation"
	if e.Capture.CallID != "" {
		e.Capture.Correlation = "reported runtime call ID"
	}
	e.Tool, e.Subject, e.Reason = audit.Text(e.Tool), audit.Text(e.Subject), audit.Text(e.Reason)
	e.Detail = audit.ProjectDetail(e.Detail)
	if err := g.record(e); err != nil {
		return g.fail(err)
	}
	return nil
}

func decisionOf(v Verdict) string {
	if v.Allowed {
		return DecisionAllowed
	}
	return DecisionRefused
}

func decide(f func() Verdict) (v Verdict) {
	defer func() {
		if r := recover(); r != nil {
			v = refuse("the gate failed deciding this call, so it is refused: %v", r)
		}
	}()
	return f()
}

func unrecorded(err error) string {
	return fmt.Sprintf("the timeline could not record this call, and a call nobody can audit does not run: %v", err)
}

func deny(why string) *copilot.PreToolUseHookOutput {
	return &copilot.PreToolUseHookOutput{PermissionDecision: "deny", PermissionDecisionReason: why}
}

func reject(why string) rpc.PermissionDecision { return &rpc.PermissionDecisionReject{Feedback: &why} }

// describe names a permission request for the timeline: the tool or kind, what it touches, and
// the arguments it carries.
func (b Bounds) describe(req rpc.PermissionRequest) (string, string, any) {
	switch r := req.(type) {
	case nil:
		return "unknown", "", nil
	case *rpc.PermissionRequestRead:
		return "read", b.name(r.Path), nil
	case *rpc.PermissionRequestWrite:
		return "write", b.name(r.FileName), nil
	case *rpc.PermissionRequestMCP:
		return r.ToolName, b.subject(r.ToolName, r.Args), r.Args
	case *rpc.PermissionRequestHook:
		return r.ToolName, b.subject(r.ToolName, r.ToolArgs), r.ToolArgs
	case *rpc.PermissionRequestCustomTool:
		return r.ToolName, "", r.Args
	case *rpc.PermissionRequestShell:
		return "shell", clip(r.FullCommandText), nil
	}
	return string(req.Kind()), "", nil
}

// subject names what a call is about, as the pack names it.
func (b Bounds) subject(tool string, args any) string {
	fields, _ := args.(map[string]any)
	pick := func(keys ...string) string {
		for _, k := range keys {
			switch v := fields[k].(type) {
			case string:
				return b.name(v)
			case []any:
				parts := make([]string, 0, len(v))
				for _, item := range v {
					if s, ok := item.(string); ok {
						parts = append(parts, b.name(s))
					}
				}
				return strings.Join(parts, ", ")
			}
		}
		return ""
	}
	switch {
	case tool == "view" || tool == "create" || tool == "edit":
		return pick("path")
	case tool == "apply_patch":
		var named []string
		for _, line := range strings.Split(patchText(args), "\n") {
			for _, op := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
				if path, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), op); ok {
					named = append(named, b.name(strings.TrimSpace(path)))
				}
			}
		}
		return strings.Join(named, ", ")
	case tool == "glob" || tool == "grep" || tool == "rg":
		pattern, _ := fields["pattern"].(string)
		return strings.TrimSpace(pick("paths") + " " + pattern)
	case tool == "bash":
		command, _ := fields["command"].(string)
		return clip(command)
	case strings.HasPrefix(tool, Server+"-"):
		if name, ok := fields["queryName"].(string); ok {
			return name + " on " + pick("database")
		}
		return pick("tests", "query", "database", "basePath", "file_path", "workspace_uri")
	}
	return ""
}

// name is a path as the pack names it, or resolved in full when it lies outside, so an attempt
// on another directory is recorded as where it actually pointed.
func (b Bounds) name(p string) string {
	real, err := b.resolve(p)
	if err != nil {
		return clip(p)
	}
	return b.rel(real)
}

func detail(args any) string {
	return audit.Detail(args)
}

// resultText is what a tool reported back to the agent.
func resultText(result any) string {
	switch r := result.(type) {
	case map[string]any:
		if s, ok := r["textResultForLlm"].(string); ok {
			return s
		}
	case copilot.ToolResult:
		return r.TextResultForLLM
	case string:
		return r
	}
	return ""
}

// clip keeps the first maxDetail bytes, cut on a character boundary.
func clip(s string) string {
	if len(s) <= maxDetail {
		return s
	}
	const mark = "[truncated]"
	cut := maxDetail - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}
