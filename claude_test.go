package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The test binary also plays a fake claude, so the driver can be tested
// without calling a model. It speaks just enough stream-json.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_CLAUDE_FOR_CHIT") == "1" {
		fakeClaude()
		return
	}
	if os.Getenv("FAKE_CODEX_FOR_CHIT") == "1" {
		fakeCodex()
		return
	}
	os.Exit(m.Run())
}

// fakeModel is the model the fake claude reports.
var fakeModel = "claude-fake-1-0"

func fakeClaude() {
	if slices.Contains(os.Args[1:], "--version") {
		fmt.Println("9.9.9 (Fake Claude)")
		return
	}
	if f := os.Getenv("FAKE_CLAUDE_ARGS"); f != "" && !slices.Contains(os.Args, "--no-session-persistence") {
		os.WriteFile(f, []byte(strings.Join(os.Args[1:], "\n")), 0o600)
	}
	if i := slices.Index(os.Args, "--resume"); i > 0 && os.Args[i+1] == "missing-session" {
		fmt.Fprintln(os.Stderr, "No conversation found with session ID: missing-session")
		os.Exit(1)
	}
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	// chit's tools, as Claude Code reports them: connected, unless a message
	// says TOOLSDOWN (they failed, and a reconnect fixes them), TOOLSDEAD
	// (they failed for good) or TOOLSSLOW (they start for a while).
	tools, fixable, starting, reconnects := "connected", true, 0, 0
	// usageRequest answers the control requests that ask about usage or
	// chit's tools, as Claude Code does at any point, even mid-turn. It
	// reports whether line was one.
	usageRequest := func(line []byte) bool {
		var m struct {
			Type      string
			RequestID string `json:"request_id"`
			Request   struct{ Subtype string }
		}
		json.Unmarshal(line, &m)
		var resp any
		switch {
		case m.Type != "control_request":
			return false
		case m.Request.Subtype == "get_usage":
			resp = map[string]any{"rate_limits_available": true, "rate_limits": map[string]any{
				"five_hour":      map[string]any{"utilization": 18, "resets_at": "2026-12-02T17:49:59.798583+00:00"},
				"seven_day":      map[string]any{"utilization": 40.5, "resets_at": "2026-12-04T02:59:59+00:00"},
				"seven_day_opus": nil}}
		case m.Request.Subtype == "get_context_usage":
			resp = map[string]any{"totalTokens": 28821, "maxTokens": 1000000, "percentage": 3}
		case m.Request.Subtype == "mcp_status":
			chit := map[string]any{"name": "chit", "status": tools}
			if starting > 0 {
				starting--
				chit["status"] = "pending"
			} else if tools == "failed" {
				chit["error"], chit["error_code"] = "MCP server connection timed out after 30000ms", "CONNECT_TIMEOUT"
			}
			resp = map[string]any{"mcpServers": []any{map[string]any{"name": "other", "status": "failed"}, chit}}
		case m.Request.Subtype == "mcp_reconnect":
			reconnects++
			if !fixable {
				out.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": m.RequestID, "error": "Failed to reconnect to chit"}})
				return true
			}
			tools, resp = "connected", map[string]any{}
		default:
			return false
		}
		out.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": m.RequestID, "response": resp}})
		return true
	}
	for in.Scan() {
		if usageRequest(in.Bytes()) {
			continue
		}
		var msg struct {
			Type      string
			RequestID string `json:"request_id"`
			Request   struct{ Subtype, Model string }
			Message   struct{ Content json.RawMessage }
			Priority  string
			UUID      string
		}
		json.Unmarshal(in.Bytes(), &msg)
		// The text of a user message, and how many images came with it.
		text, images := "", 0
		if json.Unmarshal(msg.Message.Content, &text) != nil {
			var blocks []struct{ Type, Text string }
			json.Unmarshal(msg.Message.Content, &blocks)
			for _, b := range blocks {
				switch b.Type {
				case "text":
					text += b.Text
				case "image":
					images++
				}
			}
		}
		switch msg.Type {
		case "control_request":
			switch msg.Request.Subtype {
			case "set_model":
				fakeModel = "claude-" + cmp.Or(msg.Request.Model, "default") + "-9-9"
				out.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": msg.RequestID, "response": map[string]any{"model": fakeModel}}})
			case "initialize":
				effort := []string{"low", "high"}
				out.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": msg.RequestID, "response": map[string]any{"account": map[string]any{"email": "ada@example.com", "subscriptionType": "Claude Max"}, "models": []any{
					map[string]any{"value": "default", "resolvedModel": "claude-fake-2-0", "supportedEffortLevels": effort},
					map[string]any{"value": "fake", "resolvedModel": "claude-fake-2-0", "supportedEffortLevels": effort},
					map[string]any{"value": "claude-fake-1-0", "resolvedModel": "claude-fake-1-0", "supportedEffortLevels": []string{"max"}},
					map[string]any{"value": "claude-old-0-1"},
				}}}})
			case "set_permission_mode", "interrupt", "apply_flag_settings":
				out.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": msg.RequestID, "response": map[string]any{}}})
			default:
				out.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": msg.RequestID, "error": "unsupported"}})
			}
		case "user":
			if images > 0 {
				text += fmt.Sprintf(" [images=%d]", images)
			}
			switch {
			case strings.Contains(text, "TOOLSDOWN"):
				tools = "failed"
			case strings.Contains(text, "TOOLSDEAD"):
				tools, fixable = "failed", false
			case strings.Contains(text, "TOOLSSLOW"):
				starting = 3
			}
			if strings.Contains(text, "HOLD") {
				// A turn that stays open, running a foreground subagent, until a
				// steered message finishes it or an interrupt stops it.
				out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": "fake-session", "model": fakeModel})
				out.Encode(map[string]any{"type": "assistant", "parent_tool_use_id": nil, "message": map[string]any{"content": []any{
					map[string]any{"type": "tool_use", "id": "toolu_agent", "name": "Agent", "input": map[string]any{"prompt": "work"}}}}})
				backgrounded, queued := false, []string{}
				for in.Scan() {
					if usageRequest(in.Bytes()) {
						continue
					}
					var m struct {
						Type, RequestID, Priority, UUID string
						RequestIDRaw                    string `json:"request_id"`
						Request                         struct {
							Subtype      string
							ToolUseID    string `json:"tool_use_id"`
							CancelQueued bool   `json:"cancel_queued"`
						}
						Message struct{ Content string }
					}
					json.Unmarshal(in.Bytes(), &m)
					ok := func(resp any) {
						out.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": m.RequestIDRaw, "response": resp}})
					}
					if m.Type == "control_request" && m.Request.Subtype == "background_tasks" {
						backgrounded = m.Request.ToolUseID == "toolu_agent"
						ok(map[string]any{"backgrounded": backgrounded})
						continue
					}
					if m.Type == "control_request" && m.Request.Subtype == "interrupt" {
						cancelled := []string{}
						if m.Request.CancelQueued {
							cancelled = queued
						}
						ok(map[string]any{"still_queued": []string{}, "cancelled": cancelled})
						for _, u := range cancelled {
							out.Encode(map[string]any{"type": "command_lifecycle", "command_uuid": u, "state": "cancelled"})
						}
						out.Encode(map[string]any{"type": "result", "subtype": "error_during_execution", "session_id": "fake-session"})
						break
					}
					if m.Type == "user" {
						out.Encode(map[string]any{"type": "command_lifecycle", "command_uuid": m.UUID, "state": "queued"})
						if !strings.Contains(m.Message.Content, "FINISH") {
							queued = append(queued, m.UUID)
							continue
						}
						out.Encode(map[string]any{"type": "command_lifecycle", "command_uuid": m.UUID, "state": "started"})
						out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
							map[string]any{"type": "text", "text": fmt.Sprintf("steered (%s): %s backgrounded=%v", m.Priority, m.Message.Content, backgrounded)}}}})
						out.Encode(map[string]any{"type": "command_lifecycle", "command_uuid": m.UUID, "state": "completed"})
						out.Encode(map[string]any{"type": "result", "subtype": "success", "session_id": "fake-session"})
						break
					}
				}
				continue
			}
			if strings.Contains(text, "TODOS") {
				// Todos with Claude Code's todo tools, a background command and a
				// subagent, as the stream reports them.
				out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": "fake-session", "model": fakeModel})
				use := func(id, name string, input any) {
					out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
						map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}}}})
				}
				result := func(id, text string) {
					out.Encode(map[string]any{"type": "user", "message": map[string]any{"content": []any{
						map[string]any{"type": "tool_result", "tool_use_id": id, "content": text}}}})
				}
				use("t1", "TaskCreate", map[string]any{"subject": "alpha"})
				result("t1", "Task #1 created successfully: alpha")
				use("t2", "TaskCreate", map[string]any{"subject": "beta"})
				result("t2", "Task #2 created successfully: beta")
				use("t3", "TaskUpdate", map[string]any{"taskId": "1", "status": "completed"})
				use("t4", "TaskUpdate", map[string]any{"taskId": "2", "status": "in_progress"})
				sys := func(m map[string]any) { m["type"] = "system"; out.Encode(m) }
				sys(map[string]any{"subtype": "task_started", "task_id": "b1", "task_type": "local_bash", "description": "Run the tests", "is_backgrounded": true})
				sys(map[string]any{"subtype": "task_started", "task_id": "a1", "task_type": "local_agent", "description": "Review the diff", "is_backgrounded": false})
				sys(map[string]any{"subtype": "task_progress", "task_id": "a1", "description": "Reading hub.ts", "last_tool_name": "Read"})
				sys(map[string]any{"subtype": "task_started", "task_id": "s1", "task_type": "local_bash", "description": "a subagent's own", "owned_by_subagent": true})
				sys(map[string]any{"subtype": "task_notification", "task_id": "a1", "status": "completed", "summary": "Looks fine."})
				out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "planned"}}}})
				out.Encode(map[string]any{"type": "result", "subtype": "success", "session_id": "fake-session"})
				continue
			}
			if strings.Contains(text, "LIMITED") || strings.Contains(text, "RETRY") {
				// A turn stopped by a usage limit, or one with retries.
				out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": "fake-session", "model": fakeModel})
				if strings.Contains(text, "RETRY") {
					for n := 1; n <= 3; n++ {
						out.Encode(map[string]any{"type": "system", "subtype": "api_retry", "attempt": n, "max_retries": 10, "retry_delay_ms": 500, "error_status": 529, "error": "overloaded"})
					}
					out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "made it"}}}})
					out.Encode(map[string]any{"type": "result", "subtype": "success", "session_id": "fake-session"})
					continue
				}
				out.Encode(map[string]any{"type": "rate_limit_event", "rate_limit_info": map[string]any{
					"status": "rejected", "resetsAt": 1796233800, "rateLimitType": "five_hour", "overageStatus": "rejected", "isUsingOverage": false,
					"unifiedWindows": map[string]any{"five_hour": map[string]any{"utilization": 1.0, "resetsAt": 1796233800, "status": "rejected"},
						"seven_day": map[string]any{"utilization": 0.5, "resetsAt": 1796353200, "status": "allowed"}}}})
				out.Encode(map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": "You've hit your limit", "session_id": "fake-session"})
				continue
			}
			if strings.Contains(text, "BACKGROUND") {
				// A turn that leaves a background task running, which later
				// finishes and starts a turn by itself, as Claude Code does.
				task := []any{map[string]any{"task_id": "t1", "task_type": "local_bash"}}
				out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": "fake-session", "model": fakeModel})
				out.Encode(map[string]any{"type": "system", "subtype": "background_tasks_changed", "tasks": task})
				out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "started"}}}})
				out.Encode(map[string]any{"type": "result", "subtype": "success", "session_id": "fake-session"})
				time.Sleep(600 * time.Millisecond)
				out.Encode(map[string]any{"type": "system", "subtype": "background_tasks_changed", "tasks": []any{}})
				out.Encode(map[string]any{"type": "system", "subtype": "task_notification", "task_id": "t1", "status": "completed"})
				out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": "fake-session", "model": fakeModel})
				out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "background done"}}}})
				out.Encode(map[string]any{"type": "result", "subtype": "success", "session_id": "fake-session"})
				continue
			}
			out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": "fake-session", "model": fakeModel})
			reply := "echo: " + text
			if msg.Priority != "" {
				reply = "echo (" + msg.Priority + "): " + text
			}
			// A request for permission, as Claude Code sends: to use a tool,
			// to ask the human questions, or to leave plan mode with a plan.
			request := func(tool string, input map[string]any) string {
				out.Encode(map[string]any{"type": "control_request", "request_id": "req-1", "request": map[string]any{
					"subtype": "can_use_tool", "tool_name": tool, "input": input,
					"permission_suggestions": []any{map[string]any{"type": "addRules", "behavior": "allow", "destination": "localSettings",
						"rules": []any{map[string]any{"toolName": tool, "ruleContent": "echo hi"}}}}}})
				for in.Scan() && usageRequest(in.Bytes()) {
				}
				var resp struct {
					Response struct {
						Response struct {
							Behavior, Message  string
							UpdatedInput       map[string]any  `json:"updatedInput"`
							UpdatedPermissions json.RawMessage `json:"updatedPermissions"`
						}
					}
				}
				json.Unmarshal(in.Bytes(), &resp)
				r := resp.Response.Response
				reply := r.Behavior + " " + r.Message
				if r.UpdatedInput["answers"] != nil {
					b, _ := json.Marshal(r.UpdatedInput["answers"])
					reply += "answers " + string(b)
				}
				if len(r.UpdatedPermissions) > 0 {
					reply += "permissions " + string(r.UpdatedPermissions)
				}
				return reply
			}
			switch {
			case strings.Contains(text, "TOOLS?"):
				reply = fmt.Sprintf("tools %s, reconnects %d", tools, reconnects)
				if starting > 0 {
					reply += " (starting)"
				}
			case strings.Contains(text, "TOOL") && !strings.Contains(text, "TOOLS"):
				reply = request("Bash", map[string]any{"command": "echo hi"})
			case strings.Contains(text, "ASK"):
				reply = request("AskUserQuestion", map[string]any{"questions": []any{
					map[string]any{"question": "Which color?", "header": "Color", "multiSelect": false,
						"options": []any{map[string]any{"label": "Red", "description": "warm"}, map[string]any{"label": "Blue"}}}}})
			case strings.Contains(text, "PLAN"):
				reply = request("ExitPlanMode", map[string]any{"plan": "# Plan\n1. Do it."})
			}
			out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
				map[string]any{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "/x/y.go"}},
				map[string]any{"type": "text", "text": strings.TrimSpace(reply)},
			}}})
			out.Encode(map[string]any{"type": "result", "subtype": "success", "session_id": "fake-session"})
		}
	}
}

func useFakeClaude(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHIT_CLAUDE", exe)
	t.Setenv("FAKE_CLAUDE_FOR_CHIT", "1")
}

// events records what a runtime reports.
type events struct{ ch chan string }

func newEvents() *events { return &events{ch: make(chan string, 100)} }

func (e *events) Status(s, session string) { e.ch <- "status " + s + " " + session }
func (e *events) Model(name string)        { e.ch <- "model " + name }
func (e *events) Output(kind, text string) { e.ch <- "output " + kind + " " + text }
func (e *events) Undelivered(tag string)   { e.ch <- "undelivered " + tag }
func (e *events) Live(l Live) {
	b, _ := json.Marshal(l)
	e.ch <- "live " + string(b)
}
func (e *events) Usage(u Usage) {
	b, _ := json.Marshal(u)
	e.ch <- "usage " + string(b)
}
func (e *events) Notice(kind, text string, until int64) {
	e.ch <- fmt.Sprintf("notice %s %s until=%d", kind, text, until)
}
func (e *events) Approval(r ApprovalRequest) {
	id, tool, in := r.ID, r.Tool, r.Input
	e.ch <- "approval " + id + " " + tool + " " + string(in)
}

// waitFor returns the next event that starts with prefix, failing after a while.
func (e *events) waitFor(t *testing.T, prefix string) string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-e.ch:
			if strings.HasPrefix(ev, prefix) {
				return ev
			}
		case <-deadline:
			t.Fatalf("no event starting with %q", prefix)
		}
	}
}

func TestClaudeTurns(t *testing.T) {
	useFakeClaude(t)
	ev := newEvents()
	p, err := claudeRuntime{}.Start(AgentSpec{Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()

	if err := p.Send("hello", nil); err != nil {
		t.Fatal(err)
	}
	if got := ev.waitFor(t, "model"); got != "model claude-fake-1-0" {
		t.Errorf("model = %q", got)
	}
	if got := ev.waitFor(t, "status working"); got != "status working fake-session" {
		t.Errorf("first status = %q", got)
	}
	if got := ev.waitFor(t, "output tool"); got != "output tool Read: /x/y.go" {
		t.Errorf("tool output = %q", got)
	}
	if got := ev.waitFor(t, "output text"); got != "output text echo: hello" {
		t.Errorf("text output = %q", got)
	}
	ev.waitFor(t, "status idle fake-session")

	// Approvals go out and the answers come back in.
	p.Send("use a TOOL", nil)
	if got := ev.waitFor(t, "approval"); got != `approval req-1 Bash {"command":"echo hi"}` {
		t.Errorf("approval = %q", got)
	}
	ev.waitFor(t, "status approval")
	if err := p.Answer("req-1", Answer{Note: "not now"}); err != nil {
		t.Fatal(err)
	}
	if got := ev.waitFor(t, "output text"); got != "output text deny The human denied this, and said:\nnot now" {
		t.Errorf("after denying = %q", got)
	}
	ev.waitFor(t, "status idle")
	p.Send("another TOOL", nil)
	ev.waitFor(t, "approval")
	p.Answer("req-1", Answer{Allow: true})
	if got := ev.waitFor(t, "output text"); got != "output text allow" {
		t.Errorf("after allowing = %q", got)
	}

	// Live settings, and others that need a restart.
	if err := p.SetLive("model", "sonnet"); err != nil {
		t.Errorf("set model: %v", err)
	}
	if got := ev.waitFor(t, "model"); got != "model claude-sonnet-9-9" {
		t.Errorf("model after switching = %q", got)
	}
	if err := p.SetLive("permission_mode", "acceptEdits"); err != nil {
		t.Errorf("set permission mode: %v", err)
	}
	if err := p.SetLive("effort", "high"); err != nil {
		t.Errorf("set effort: %v", err)
	}
	if err := p.Interrupt(); err != nil {
		t.Errorf("interrupt: %v", err)
	}

	p.Stop()
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("process didn't end")
	}
	if p.Err() != "" {
		t.Errorf("process error = %q", p.Err())
	}
}

// chit's tools reconnect when they failed to start, as on a machine under
// heavy load (issue #15), and the agent's conversation hears if they still
// don't.
func TestClaudeReconnectsTools(t *testing.T) {
	useFakeClaude(t)
	defer func(d time.Duration) { toolsPoll = d }(toolsPoll)
	toolsPoll = 50 * time.Millisecond
	ask := func(p Process, ev *events, text string) string {
		t.Helper()
		p.Send(text, nil)
		got := ev.waitFor(t, "output text")
		ev.waitFor(t, "status idle")
		return got
	}
	settle := func(p Process, ev *events, want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			got := ask(p, ev, "TOOLS?")
			if got == "output text "+want || time.Now().After(deadline) {
				if got != "output text "+want {
					t.Errorf("got %q, want %q", got, want)
				}
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	ev := newEvents()
	p, err := claudeRuntime{}.Start(AgentSpec{Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	ask(p, ev, "hello")
	settle(p, ev, "tools connected, reconnects 0") // nothing to do
	ask(p, ev, "TOOLSDOWN")
	settle(p, ev, "tools connected, reconnects 1")
	ask(p, ev, "TOOLSSLOW") // starting, then connected: no reconnect
	settle(p, ev, "tools connected, reconnects 1")

	ev = newEvents()
	p2, err := claudeRuntime{}.Start(AgentSpec{Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Stop()
	p2.Send("TOOLSDEAD", nil)
	got := ev.waitFor(t, "output error")
	if !strings.Contains(got, "chit's tools didn't connect (MCP server connection timed out after 30000ms)") {
		t.Errorf("error = %q", got)
	}
}

func TestClaudeBackgroundTasks(t *testing.T) {
	useFakeClaude(t)
	ev := newEvents()
	p, err := claudeRuntime{}.Start(AgentSpec{Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	p.Send("start something in the BACKGROUND", nil)
	var statuses []string
	deadline := time.After(10 * time.Second)
	for len(statuses) < 5 {
		select {
		case e := <-ev.ch:
			if s, ok := strings.CutPrefix(e, "status "); ok {
				statuses = append(statuses, strings.Fields(s)[0])
			}
		case <-deadline:
			t.Fatalf("statuses so far: %v", statuses)
		}
	}
	// The task list empties just before Claude starts its own turn, so the
	// agent is idle for a moment in between.
	want := []string{"working", "background", "idle", "working", "idle"}
	if !slices.Equal(statuses, want) {
		t.Errorf("statuses = %v, want %v", statuses, want)
	}
}

func TestClaudeArgs(t *testing.T) {
	args := claudeArgs(AgentSpec{
		SessionID:    "s1",
		Instructions: "You are x.",
		MCPConfig:    "/run/mcp.json",
		Settings: map[string]string{
			"model": "opus", "effort": "high", "permission_mode": "acceptEdits",
			"allowed_tools": "Bash(git diff *)\n\n Read ", "disallowed_tools": "WebFetch",
			"instructions": "Be brief.", "args": "--max-turns 5",
		},
	})
	got := strings.Join(args, " ")
	for _, want := range []string{
		"-p --input-format stream-json --output-format stream-json --verbose",
		"--permission-prompts host --permission-prompt-tool stdio --system-prompt-snapshot off",
		"--resume s1", "--model opus", "--effort high", "--permission-mode acceptEdits",
		"--mcp-config /run/mcp.json", "--append-system-prompt You are x.\n\nBe brief.",
		"--allowedTools mcp__chit Bash(git diff *) Read", "--disallowedTools WebFetch",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("args lack %q:\n%s", want, got)
		}
	}
	if !strings.HasSuffix(got, "--max-turns 5") {
		t.Errorf("extra args aren't last: %s", got)
	}
	if strings.Contains(strings.Join(claudeArgs(AgentSpec{}), " "), "--resume") {
		t.Error("a new session resumes")
	}
}

func TestClaudeSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	write := func(dir, id string, age time.Duration, lines ...string) {
		path := filepath.Join(claudeProject(dir), id+".jsonl")
		os.MkdirAll(filepath.Dir(path), 0o700)
		os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
		mtime := time.Now().Add(-age)
		os.Chtimes(path, mtime, mtime)
	}
	filler := strings.Repeat(`{"type":"mode","mode":"normal"}`+"\n", 2*transcriptTail/32)
	write("/work/proj", "aaaa", time.Minute,
		strings.TrimSuffix(filler, "\n"),
		`{"type":"user","message":{"content":"<command-name>/clear</command-name>"}}`,
		`{"type":"user","message":{"content":"Fix the build"}}`,
		`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"Done:   the build\n is green."}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}]}}`,
		`{"type":"ai-title","aiTitle":"Fix the build"}`,
		`{"type":"user","isSidechain":true,"message":{"content":"from a subagent"}}`,
		`{"type":"user","message":{"content":"Thanks"}}`,
		`{"type":"custom-title","customTitle":"Build fixes"}`,
		`not json`)
	write("/work/proj", "bbbb", time.Hour, `{"type":"user","message":{"content":"hello"}}`,
		`{"type":"user","message":{"content":"[chit] A new message:\n\n— direct message from adam (human) (#33):\nWhat colour is a quince?"}}`,
		`{"type":"user","message":{"content":"[chit] 2 new messages:\n\n— #builds, posted by builder (#40, replying to #39):\nmain is red"}}`)
	write("/work/chatty", "cccc", time.Hour,
		`{"type":"user","message":{"content":"Question"}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"one"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"two"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"three"}]}}`)

	b, _ := claudeSessions("/work/proj", 9)
	if want := []string{"you: hello", "adam via chit: What colour is a quince?", "builder via chit: main is red"}; !slices.Equal(b[1].Recent, want) {
		t.Errorf("chit batches = %q, want %q", b[1].Recent, want)
	}
	sessions, total := claudeSessions("/work/proj", 9)
	if total != 2 || len(sessions) != 2 || sessions[0].ID != "aaaa" || sessions[1].ID != "bbbb" {
		t.Fatalf("sessions = %+v (of %d)", sessions, total)
	}
	if a := sessions[0]; a.Title != "Build fixes" ||
		!slices.Equal(a.Recent, []string{"you: Fix the build", "claude: Done: the build is green.", "you: Thanks"}) {
		t.Errorf("session aaaa = %+v", a)
	}
	chatty, _ := claudeSessions("/work/chatty", 9)
	if want := []string{"you: Question", "claude: two", "claude: three"}; !slices.Equal(chatty[0].Recent, want) {
		t.Errorf("recent = %q, want %q", chatty[0].Recent, want)
	}
	if s, total := claudeSessions("/work/proj", 1); len(s) != 1 || total != 2 {
		t.Errorf("limited to 1: %d of %d", len(s), total)
	}
	if s, total := claudeSessions("/nowhere", 9); len(s) != 0 || total != 0 {
		t.Errorf("empty folder: %v, %d", s, total)
	}
	if got := claudeProject("/tmp/claude-1000/x.y_z"); got != filepath.Join(home, "projects", "-tmp-claude-1000-x-y-z") {
		t.Errorf("claudeProject = %q", got)
	}
}

// The model list comes from what Claude Code tells a client that initializes
// it, with full model names.
func TestClaudeModels(t *testing.T) {
	useFakeClaude(t)
	l := fetchClaudeModels()
	if want := []string{"claude-fake-2-0", "claude-fake-1-0", "claude-old-0-1"}; !slices.Equal(l.names, want) {
		t.Errorf("names = %v, want %v", l.names, want)
	}
	if want := []string{"low", "high", "max"}; !slices.Equal(l.efforts, want) {
		t.Errorf("efforts = %v, want %v", l.efforts, want)
	}
	if l.def != "claude-fake-2-0" {
		t.Errorf("default = %q", l.def)
	}
	t.Setenv("CHIT_CLAUDE", filepath.Join(t.TempDir(), "missing"))
	if l := fetchClaudeModels(); len(l.names) != 0 {
		t.Errorf("without claude: %v", l)
	}
}

// Questions, plans and allowing for the session reach Claude as Claude Code
// expects them, and Steer marks a message for the turn under way.
func TestClaudeQuestionsAndPlans(t *testing.T) {
	useFakeClaude(t)
	ev := newEvents()
	p, err := claudeRuntime{}.Start(AgentSpec{ID: "a1", Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	// A tool, allowed for the session: Claude's suggestion, kept to the session.
	p.Send("use a TOOL", nil)
	ev.waitFor(t, "approval req-1 Bash")
	p.Answer("req-1", Answer{Allow: true, Session: true})
	if r := ev.waitFor(t, "output text"); !strings.Contains(r, `"destination":"session"`) || strings.Contains(r, "localSettings") {
		t.Errorf("allowed for the session = %q", r)
	}
	// A question: answered by its text.
	p.Send("ASK me", nil)
	ev.waitFor(t, "approval req-1 AskUserQuestion")
	p.Answer("req-1", Answer{Allow: true, Answers: map[string][]string{"Which color?": {"Red", "Blue"}}})
	if r := ev.waitFor(t, "output text"); r != `output text allow answers {"Which color?":"Red, Blue"}` {
		t.Errorf("answered = %q", r)
	}
	// A note with an answer follows it, as a message Claude reads next.
	p.Send("ASK again", nil)
	ev.waitFor(t, "approval req-1 AskUserQuestion")
	p.Answer("req-1", Answer{Allow: true, Note: "and use slash commands too", Answers: map[string][]string{"Which color?": {"Red"}}})
	if r := ev.waitFor(t, "output text"); r != `output text allow answers {"Which color?":"Red"}` {
		t.Errorf("answered with a note = %q", r)
	}
	if r := ev.waitFor(t, "output text"); !strings.Contains(r, "[chit] With their answers, the human said:\nand use slash commands too") {
		t.Errorf("the note = %q", r)
	}
	ev.waitFor(t, "status idle")
	// A plan: approved for a mode, or sent back.
	p.Send("PLAN it", nil)
	ev.waitFor(t, "approval req-1 ExitPlanMode")
	p.Answer("req-1", Answer{Allow: true, Mode: "acceptEdits"})
	if r := ev.waitFor(t, "output text"); !strings.Contains(r, `{"destination":"session","mode":"acceptEdits","type":"setMode"}`) {
		t.Errorf("plan approved = %q", r)
	}
	p.Send("PLAN again", nil)
	ev.waitFor(t, "approval req-1 ExitPlanMode")
	p.Answer("req-1", Answer{Note: "more tests"})
	if r := ev.waitFor(t, "output text"); r != "output text deny The human wants you to keep planning, and said:\nmore tests" {
		t.Errorf("plan sent back = %q", r)
	}
	// Between turns there's nothing to steer.
	ev.waitFor(t, "status idle")
	if err := p.Steer("and this", "7", nil); err != errNoTurn {
		t.Errorf("steering between turns: %v", err)
	}
}

func TestApprovalFor(t *testing.T) {
	q := approvalFor("r", "AskUserQuestion", json.RawMessage(`{"questions":[{"question":"Which?","header":"H","multiSelect":true,"options":[{"label":"A"}]}]}`))
	if q.Kind != "question" || q.Session || len(q.Questions) != 1 || q.Questions[0].ID != "Which?" || !q.Questions[0].Multi || !q.Questions[0].Other {
		t.Errorf("question = %+v", q)
	}
	pl := approvalFor("r", "ExitPlanMode", json.RawMessage(`{"plan":"# P"}`))
	if pl.Kind != "plan" || pl.Plan != "# P" {
		t.Errorf("plan = %+v", pl)
	}
	if tl := approvalFor("r", "Bash", json.RawMessage(`{}`)); tl.Kind != "tool" || !tl.Session {
		t.Errorf("tool = %+v", tl)
	}
	if got := sessionPermissions("Bash", nil); len(got) != 1 || got[0]["type"] != "addRules" {
		t.Errorf("without suggestions = %v", got)
	}
}

// A steer moves a foreground subagent to the background, then reaches the
// turn under way; one the turn drops when it's interrupted is reported
// undelivered.
func TestClaudeSteering(t *testing.T) {
	useFakeClaude(t)
	ev := newEvents()
	p, err := claudeRuntime{}.Start(AgentSpec{ID: "a1", Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	p.Send("HOLD on", nil)
	ev.waitFor(t, "status working")
	ev.waitFor(t, "output tool Agent")
	if err := p.Steer("FINISH please", "5", nil); err != nil {
		t.Fatal(err)
	}
	if got := ev.waitFor(t, "output text"); got != "output text steered (next): FINISH please backgrounded=true" {
		t.Errorf("steered = %q", got)
	}
	ev.waitFor(t, "status idle")

	p.Send("HOLD again", nil)
	ev.waitFor(t, "status working")
	if err := p.Steer("later", "6", nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Interrupt(); err != nil {
		t.Fatal(err)
	}
	if got := ev.waitFor(t, "undelivered"); got != "undelivered 6" {
		t.Errorf("after interrupting = %q", got)
	}
	ev.waitFor(t, "status idle")
}

// The account's limits come at start and with each turn, how full the context
// is after each turn, and a usage limit or retries as notices, not errors.
func TestClaudeUsage(t *testing.T) {
	useFakeClaude(t)
	ev := newEvents()
	p, err := claudeRuntime{}.Start(AgentSpec{ID: "a1", Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if got := ev.waitFor(t, "usage"); got != `usage {"limits":[{"name":"5-hour","used_percent":18,"resets_at":1796233799},{"name":"Weekly","used_percent":40.5,"resets_at":1796353199}]}` {
		t.Errorf("limits at start = %s", got)
	}
	p.Send("hi", nil)
	if got := ev.waitFor(t, "usage"); got != `usage {"context":{"used":28821,"max":1000000}}` {
		t.Errorf("context = %s", got)
	}
	p.Send("LIMITED", nil)
	if got := ev.waitFor(t, "usage"); !strings.Contains(got, `{"name":"5-hour","used_percent":100,"resets_at":1796233800,"blocked":true}`) {
		t.Errorf("limits from the event = %s", got)
	}
	if got := ev.waitFor(t, "notice"); got != "notice limit Claude's 5-hour usage limit is reached. until=1796233800" {
		t.Errorf("limit notice = %s", got)
	}
	p.Send("RETRY", nil)
	if got := ev.waitFor(t, "notice"); !strings.HasPrefix(got, "notice retry Claude's API is failing (overloaded, 529)") {
		t.Errorf("retry notice = %s", got)
	}
	if got := ev.waitFor(t, "output text"); got != "output text made it" {
		t.Errorf("after retries = %s", got)
	}
}

// The account Claude Code is signed in to, and its limits, are found without
// an agent.
func TestClaudeProbeLimits(t *testing.T) {
	useFakeClaude(t)
	l, err := claudeRuntime{}.ProbeLimits(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(l)
	if string(b) != `{"runtime":"claude","account":"ada@example.com","plan":"Claude Max","limits":[{"name":"5-hour","used_percent":18,"resets_at":1796233799},{"name":"Weekly","used_percent":40.5,"resets_at":1796353199}]}` {
		t.Errorf("probe = %s", b)
	}
}

// Todos from Claude Code's todo tools, and its tasks: background commands
// and subagents, but not a subagent's own; and the effort changes live.
func TestClaudeLive(t *testing.T) {
	useFakeClaude(t)
	ev := newEvents()
	p, err := claudeRuntime{}.Start(AgentSpec{ID: "a1", Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	p.Send("TODOS please", nil)
	var last string
	for {
		got := ev.waitFor(t, "")
		if strings.HasPrefix(got, "live ") {
			last = got
		}
		if got == "output text planned" {
			break
		}
	}
	var l Live
	json.Unmarshal([]byte(strings.TrimPrefix(last, "live ")), &l)
	if len(l.Todos) != 2 || l.Todos[0] != (Todo{"alpha", "completed"}) || l.Todos[1] != (Todo{"beta", "in_progress"}) {
		t.Errorf("todos = %+v", l.Todos)
	}
	if len(l.Tasks) != 2 || l.Tasks[0].Kind != "shell" || !l.Tasks[0].Background || l.Tasks[0].Status != "running" ||
		l.Tasks[1].Kind != "agent" || l.Tasks[1].Status != "completed" || l.Tasks[1].Progress != "Reading hub.ts · Read" || l.Tasks[1].Summary != "Looks fine." {
		t.Errorf("tasks = %+v", l.Tasks)
	}
	// The next turn drops tasks that ended.
	ev.waitFor(t, "status idle")
	p.Send("hi", nil)
	got := ev.waitFor(t, "live")
	json.Unmarshal([]byte(strings.TrimPrefix(got, "live ")), &l)
	if len(l.Tasks) != 1 || l.Tasks[0].ID != "b1" || len(l.Todos) != 2 {
		t.Errorf("next turn = %s", got)
	}
	if err := p.SetLive("effort", "high"); err != nil {
		t.Errorf("effort live: %v", err)
	}
	if err := p.SetLive("effort", ""); err == nil {
		t.Error("clearing the effort should take a restart")
	}
}
