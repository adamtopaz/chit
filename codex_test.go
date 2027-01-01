package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeCodex plays `codex app-server` for the tests: just enough JSON-RPC.
func fakeCodex() {
	if slices.Contains(os.Args[1:], "--version") {
		fmt.Println("codex-cli 9.9.9")
		return
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	out := json.NewEncoder(os.Stdout)
	type msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
	}
	read := func() (msg, bool) {
		var m msg
		if !in.Scan() {
			return m, false
		}
		json.Unmarshal(in.Bytes(), &m)
		return m, true
	}
	respond := func(id json.RawMessage, result any) { out.Encode(map[string]any{"id": id, "result": result}) }
	notify := func(method string, params any) { out.Encode(map[string]any{"method": method, "params": params}) }
	// ask sends a request to the client and waits for its result.
	reqID := 100
	ask := func(method string, params any) json.RawMessage {
		reqID++
		out.Encode(map[string]any{"id": reqID, "method": method, "params": params})
		for {
			m, ok := read()
			if !ok {
				os.Exit(0)
			}
			if m.Method == "" && string(m.ID) == fmt.Sprint(reqID) {
				return m.Result
			}
		}
	}
	thread, turns, slow := "", 0, ""
	lateTurn := "" // the turn late1 started in, while it runs
	for {
		m, ok := read()
		if !ok {
			return
		}
		var p map[string]any
		json.Unmarshal(m.Params, &p)
		switch m.Method {
		case "initialize":
			respond(m.ID, map[string]any{"userAgent": "fake"})
		case "model/list":
			respond(m.ID, map[string]any{"data": []any{
				map[string]any{"id": "gpt-fake", "hidden": false, "isDefault": true, "defaultReasoningEffort": "low",
					"supportedReasoningEfforts": []any{"low", map[string]any{"reasoningEffort": "high"}}},
				map[string]any{"id": "gpt-hidden", "hidden": true},
			}})
		case "config/read":
			cfg := map[string]any{}
			if os.Getenv("FAKE_CODEX_NO_CONFIG") == "" {
				cfg = map[string]any{"model": "gpt-config", "model_reasoning_effort": "xhigh"}
			}
			respond(m.ID, map[string]any{"config": cfg})
		case "thread/list":
			respond(m.ID, map[string]any{"data": []any{
				map[string]any{"id": "t-old", "name": "Old work", "preview": "Fix the build\n please", "updatedAt": 1796000000},
				map[string]any{"id": "t-chit", "preview": "[chit] A new message:\n\n— direct message from adam (human) (#2):\nRun the tests", "updatedAt": 1795000000},
			}})
		case "thread/read", "thread/fork":
			// Threads in files, as Codex keeps them: the first line says
			// which thread it is, and what it was forked from.
			id, _ := p["threadId"].(string)
			found, _ := filepath.Glob(filepath.Join(os.Getenv("CODEX_HOME"), "sessions", "*", "*", "*", "rollout-*-"+id+".jsonl"))
			if len(found) == 0 {
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32600, "message": "no rollout found for thread id " + id}})
				continue
			}
			var meta struct {
				Payload struct {
					ForkedFromID string `json:"forked_from_id"`
				} `json:"payload"`
			}
			b, _ := os.ReadFile(found[0])
			first, _, _ := strings.Cut(string(b), "\n")
			json.Unmarshal([]byte(first), &meta)
			if m.Method == "thread/read" {
				respond(m.ID, map[string]any{"thread": map[string]any{"id": id, "path": found[0], "forkedFromId": meta.Payload.ForkedFromID}})
				continue
			}
			nid := fmt.Sprintf("fork-%d-%s", time.Now().UnixNano(), id)
			path := filepath.Join(os.Getenv("CODEX_HOME"), "sessions", "2027", "01", "01", "rollout-2027-01-01T00-00-00-"+nid+".jsonl")
			os.MkdirAll(filepath.Dir(path), 0o700)
			line, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": nid, "forked_from_id": id, "cwd": p["cwd"]}})
			os.WriteFile(path, append(line, '\n'), 0o600)
			respond(m.ID, map[string]any{"thread": map[string]any{"id": nid, "path": path, "forkedFromId": id, "cwd": p["cwd"]}})
		case "thread/start":
			if f := os.Getenv("FAKE_CODEX_ARGS"); f != "" {
				os.WriteFile(f, m.Params, 0o600)
			}
			thread = "fake-thread"
			respond(m.ID, map[string]any{"thread": map[string]any{"id": thread}, "model": "gpt-fake"})
		case "thread/resume":
			if p["threadId"] == "missing" {
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32600, "message": "no rollout found for thread id missing"}})
				continue
			}
			thread = p["threadId"].(string)
			respond(m.ID, map[string]any{"thread": map[string]any{"id": thread}, "model": "gpt-fake"})
		case "account/read":
			respond(m.ID, map[string]any{"account": map[string]any{"type": "chatgpt", "email": "ada@example.com", "planType": "pro"}, "requiresOpenaiAuth": false})
		case "account/rateLimits/read":
			respond(m.ID, map[string]any{"rateLimits": map[string]any{
				"primary":   map[string]any{"usedPercent": 25, "windowDurationMins": 300, "resetsAt": 1796233800},
				"secondary": map[string]any{"usedPercent": 60, "windowDurationMins": 10080, "resetsAt": 1796353200}}})
		case "turn/steer":
			// The message joins the slow turn, which then finishes.
			text := p["input"].([]any)[0].(map[string]any)["text"].(string)
			if slow == "" || p["expectedTurnId"] != slow {
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32600, "message": "no active turn"}})
				continue
			}
			respond(m.ID, map[string]any{"turnId": slow})
			notify("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "text": "steered: " + text}})
			notify("turn/completed", map[string]any{"turn": map[string]any{"id": slow, "status": "completed"}})
			slow = ""
		case "thread/backgroundTerminals/list":
			// bg1's terminal still runs; gone1's has gone without a word.
			live := []any{map[string]any{"itemId": "bg1", "processId": "p1", "command": "npm run dev", "cwd": "/w"}}
			if lateTurn != "" {
				live = append(live, map[string]any{"itemId": "late1", "processId": "p3", "command": "lake build", "cwd": "/w"})
			}
			respond(m.ID, map[string]any{"data": live, "nextCursor": nil})
			// Then bg1 finishes, after its turn.
			notify("item/completed", map[string]any{"threadId": thread, "turnId": "turn-1", "item": map[string]any{
				"type": "commandExecution", "id": "bg1", "status": "completed", "command": "/bin/bash -lc 'npm run dev'",
				"processId": "p1", "exitCode": 0, "aggregatedOutput": "compiling\nready\n"}})
		case "turn/interrupt":
			respond(m.ID, map[string]any{})
			if slow != "" {
				notify("turn/completed", map[string]any{"turn": map[string]any{"id": slow, "status": "interrupted"}})
				slow = ""
			}
		case "turn/start":
			turns++
			turn := fmt.Sprintf("turn-%d", turns)
			respond(m.ID, map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}})
			notify("turn/started", map[string]any{"turn": map[string]any{"id": turn}})
			text := p["input"].([]any)[0].(map[string]any)["text"].(string)
			if n := len(p["input"].([]any)) - 1; n > 0 {
				text += fmt.Sprintf(" [images=%d]", n)
			}
			notify("item/started", map[string]any{"item": map[string]any{"type": "commandExecution", "id": "c1", "command": "/bin/bash -lc 'echo hi'"}})
			if strings.Contains(text, "COLLECT") && lateTurn != "" {
				// The command from an earlier turn ends in this one (Codex
				// reads it with write_stdin, which chit doesn't see).
				notify("item/completed", map[string]any{"threadId": thread, "turnId": lateTurn, "item": map[string]any{
					"type": "commandExecution", "id": "late1", "status": "failed", "command": "/bin/bash -lc 'lake build'",
					"processId": "p3", "exitCode": 1, "aggregatedOutput": "error: unsolved goals\n"}})
				lateTurn = ""
			}
			if strings.Contains(text, "SLOW") {
				slow = turn
				continue
			}
			if strings.Contains(text, "REVIEW") {
				for _, st := range []string{"approved", "denied"} {
					notify("item/autoApprovalReview/completed", map[string]any{
						"review": map[string]any{"status": st, "riskLevel": "low", "rationale": "Because."},
						"action": map[string]any{"type": "command", "command": "/bin/bash -lc 'touch x'"},
					})
				}
			}
			reply := "echo: " + text
			switch {
			case strings.Contains(text, "TOOL"):
				var r struct{ Decision string }
				json.Unmarshal(ask("item/commandExecution/requestApproval", map[string]any{"command": "/bin/bash -lc 'rm -rf x'", "cwd": "/w", "itemId": "c2"}), &r)
				reply = "decision: " + r.Decision
			case strings.Contains(text, "STEPS"):
				notify("turn/plan/updated", map[string]any{"threadId": thread, "turnId": turn, "plan": []any{
					map[string]any{"step": "Read the code", "status": "completed"},
					map[string]any{"step": "Fix it", "status": "inProgress"},
					map[string]any{"step": "Test", "status": "pending"}}})
			case strings.Contains(text, "LATESTART"):
				// A check left running as the turn ends.
				notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{
					"type": "commandExecution", "id": "late1", "status": "inProgress", "command": "/bin/bash -lc 'lake build'", "processId": "p3",
					"startedAtMs": time.Now().Add(-5 * time.Second).UnixMilli()}})
				lateTurn = turn
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"type": "agentMessage", "text": "checking"}})
				notify("turn/completed", map[string]any{"threadId": thread, "turn": map[string]any{"id": turn, "status": "completed"}})
				continue
			case strings.Contains(text, "BACKGROUND"):
				// One command runs on while Codex goes on; another is still
				// running as the turn ends.
				started := time.Now().Add(-5 * time.Second).UnixMilli()
				notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{
					"type": "commandExecution", "id": "bg1", "status": "inProgress", "command": "/bin/bash -lc 'npm run dev'", "processId": "p1", "startedAtMs": started}})
				notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"type": "agentMessage", "id": "m1"}})
				notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{
					"type": "commandExecution", "id": "gone1", "status": "inProgress", "command": "/bin/bash -lc 'sleep 1'", "processId": "p2"}})
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"type": "agentMessage", "text": "it's starting"}})
				notify("turn/completed", map[string]any{"threadId": thread, "turn": map[string]any{"id": turn, "status": "completed"}})
				continue
			case strings.Contains(text, "SUBAGENT"):
				// A subagent works on after the agent's turn, in its own thread.
				child := func(kv ...any) map[string]any {
					out := map[string]any{"threadId": "child-1", "turnId": "ct1"}
					for i := 0; i < len(kv); i += 2 {
						out[kv[i].(string)] = kv[i+1]
					}
					return out
				}
				notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{
					"type": "subAgentActivity", "id": "sa1", "kind": "started", "agentThreadId": "child-1", "agentPath": "/root/helper"}})
				notify("turn/started", map[string]any{"threadId": "child-1", "turn": map[string]any{"id": "ct1"}})
				notify("item/started", child("item", map[string]any{"type": "commandExecution", "id": "cc1", "status": "inProgress", "command": "/bin/bash -lc 'echo hi from child'"}))
				notify("thread/tokenUsage/updated", child("tokenUsage", map[string]any{"last": map[string]any{"totalTokens": 7}, "modelContextWindow": 100}))
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"type": "agentMessage", "text": "spawned"}})
				notify("turn/completed", map[string]any{"threadId": thread, "turn": map[string]any{"id": turn, "status": "completed"}})
				var r struct{ Decision string }
				json.Unmarshal(ask("item/commandExecution/requestApproval", child("command", "/bin/bash -lc 'touch y'", "cwd", "/w", "itemId", "cc2")), &r)
				notify("item/completed", child("item", map[string]any{"type": "agentMessage", "text": "hi from child, " + r.Decision}))
				notify("turn/completed", map[string]any{"threadId": "child-1", "turn": map[string]any{"id": "ct1", "status": "completed"}})
				notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{
					"type": "subAgentActivity", "id": "sa2", "kind": "completed", "agentThreadId": "child-1", "agentPath": "/root/helper"}})
				continue
			case strings.Contains(text, "LIMIT"):
				notify("account/rateLimits/updated", map[string]any{"rateLimits": map[string]any{
					"primary": map[string]any{"usedPercent": 100, "windowDurationMins": 300, "resetsAt": 1796233900}, "rateLimitReachedType": "rate_limit_reached"}})
				notify("turn/completed", map[string]any{"turn": map[string]any{"id": turn, "status": "failed",
					"error": map[string]any{"message": "You've hit your usage limit.", "codexErrorInfo": "usageLimitExceeded"}}})
				continue
			case strings.Contains(text, "ASK"):
				res := ask("item/tool/requestUserInput", map[string]any{"threadId": thread, "turnId": turn, "itemId": "q1", "questions": []any{
					map[string]any{"id": "color", "header": "Color", "question": "Which color?", "isOther": false,
						"options": []any{map[string]any{"label": "Red", "description": "warm"}}},
					map[string]any{"id": "name", "header": "Name", "question": "Your name?", "options": nil, "isSecret": true},
				}})
				reply = "answers: " + string(res)
				if strings.Contains(text, "STAY") {
					// The turn goes on, for a message to join it.
					notify("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "text": reply}})
					slow = turn
					continue
				}
			case strings.Contains(text, "ASYNCQ"):
				// Questions asked without waiting: in an agent message.
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{
					"type": "agentMessage", "id": "m-q", "text": "A question for you.", "delivery": "async",
					"questions": []any{map[string]any{"title": "Which approach?", "options": []any{"Fast", "Careful"}}, map[string]any{"title": "Anything else?"}}}})
			case strings.Contains(text, "CHIT"):
				var r struct{ Action string }
				json.Unmarshal(ask("mcpServer/elicitation/request", map[string]any{"serverName": "chit", "message": "Allow?", "mode": "form"}), &r)
				reply = "chit tool: " + r.Action
			}
			sb, _ := p["sandboxPolicy"].(map[string]any)
			reply += fmt.Sprintf(" [model=%v effort=%v sandbox=%v net=%v policy=%v]", p["model"], p["effort"], sb["type"], sb["networkAccess"], p["approvalPolicy"])
			if p["approvalsReviewer"] != "user" {
				reply += fmt.Sprintf(" reviewer=%v", p["approvalsReviewer"])
			}
			notify("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "text": reply}})
			notify("thread/tokenUsage/updated", map[string]any{"threadId": thread, "turnId": turn, "tokenUsage": map[string]any{
				"last": map[string]any{"totalTokens": 51000}, "total": map[string]any{"totalTokens": 90000}, "modelContextWindow": 272000}})
			notify("turn/completed", map[string]any{"turn": map[string]any{"id": turn, "status": "completed"}})
		}
	}
}

func useFakeCodex(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHIT_CODEX", exe)
	t.Setenv("FAKE_CODEX_FOR_CHIT", "1")
	args := filepath.Join(t.TempDir(), "thread-start.json")
	t.Setenv("FAKE_CODEX_ARGS", args)
	return args
}

func TestCodexTurns(t *testing.T) {
	args := useFakeCodex(t)
	dir := t.TempDir()
	mcp := filepath.Join(dir, "mcp.json")
	os.WriteFile(mcp, []byte(`{"mcpServers":{"chit":{"type":"stdio","command":"/bin/chit","args":["mcp"],"env":{"CHIT_HUB":"https://hub","CHIT_AGENT_TOKEN":"chit_agent_t"}}}}`), 0o600)
	ev := newEvents()
	p, err := codexRuntime{}.Start(AgentSpec{Dir: dir, Instructions: "You are x.", MCPConfig: mcp,
		Settings: map[string]string{"model": "gpt-a", "effort": "high", "network": "on", "instructions": "Be brief."}}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()

	// What the thread started with.
	var start struct {
		Cwd, Model, ApprovalPolicy, ApprovalsReviewer, Sandbox, DeveloperInstructions string
		Config                                                                        struct {
			MCPServers map[string]struct {
				Command string
				Args    []string
				Env     map[string]string
			} `json:"mcp_servers"`
		}
	}
	b, _ := os.ReadFile(args)
	json.Unmarshal(b, &start)
	if start.Cwd != dir || start.Model != "gpt-a" || start.ApprovalPolicy != "on-request" || start.ApprovalsReviewer != "user" || start.Sandbox != "workspace-write" ||
		start.DeveloperInstructions != "You are x.\n\nBe brief." {
		t.Errorf("thread/start params = %s", b)
	}
	if s := start.Config.MCPServers["chit"]; s.Command != "/bin/chit" || s.Env["CHIT_AGENT_TOKEN"] != "chit_agent_t" {
		t.Errorf("MCP config = %+v", start.Config.MCPServers)
	}
	if got := ev.waitFor(t, "model"); got != "model gpt-fake" {
		t.Errorf("first model = %q", got)
	}
	if got := ev.waitFor(t, "status"); got != "status idle fake-thread" {
		t.Errorf("first status = %q", got)
	}

	p.Send("hello", nil)
	if got := ev.waitFor(t, "model"); got != "model gpt-a" {
		t.Errorf("model for the first turn = %q", got)
	}
	ev.waitFor(t, "status working fake-thread")
	if got := ev.waitFor(t, "output tool"); got != "output tool Shell: echo hi" {
		t.Errorf("tool = %q", got)
	}
	if got := ev.waitFor(t, "output text"); got != "output text echo: hello [model=gpt-a effort=high sandbox=workspaceWrite net=true policy=on-request]" {
		t.Errorf("reply = %q", got)
	}
	ev.waitFor(t, "status idle")

	// Approvals go to the human; chit's own MCP tools don't.
	p.Send("use a TOOL", nil)
	ap := ev.waitFor(t, "approval")
	if ap != `approval codex-101 Shell {"command":"rm -rf x","cwd":"/w"}` {
		t.Errorf("approval = %q", ap)
	}
	ev.waitFor(t, "status approval")
	if err := p.Answer("codex-101", Answer{}); err != nil {
		t.Fatal(err)
	}
	if got := ev.waitFor(t, "output text"); !strings.HasPrefix(got, "output text decision: decline") {
		t.Errorf("after denying = %q", got)
	}
	p.Send("another TOOL", nil)
	ev.waitFor(t, "approval codex-102")
	p.Answer("codex-102", Answer{Allow: true})
	if got := ev.waitFor(t, "output text"); !strings.HasPrefix(got, "output text decision: accept") {
		t.Errorf("after allowing = %q", got)
	}
	p.Send("call a CHIT tool", nil)
	if got := ev.waitFor(t, "output text"); !strings.HasPrefix(got, "output text chit tool: accept") {
		t.Errorf("chit tool = %q", got)
	}

	// Settings change for the next turn.
	if err := p.SetLive("model", "gpt-b"); err != nil {
		t.Fatal(err)
	}
	p.SetLive("sandbox", "read-only")
	p.SetLive("approval_policy", "never")
	if err := p.SetLive("instructions", "x"); err == nil {
		t.Error("instructions changed live")
	}
	p.Send("again", nil)
	if got := ev.waitFor(t, "model"); got != "model gpt-b" {
		t.Errorf("model after switching = %q", got)
	}
	if got := ev.waitFor(t, "output text"); got != "output text echo: again [model=gpt-b effort=high sandbox=readOnly net=<nil> policy=never]" {
		t.Errorf("reply after switching = %q", got)
	}
	ev.waitFor(t, "status idle")

	// Clearing the model and effort goes back to Codex's configured defaults,
	// rather than keeping what the last turn used.
	p.SetLive("model", "")
	p.SetLive("effort", "")
	p.Send("defaults", nil)
	if got := ev.waitFor(t, "model"); got != "model gpt-config" {
		t.Errorf("model after clearing = %q", got)
	}
	if got := ev.waitFor(t, "output text"); !strings.HasPrefix(got, "output text echo: defaults [model=gpt-config effort=xhigh ") {
		t.Errorf("reply after clearing = %q", got)
	}
	ev.waitFor(t, "status idle")
	p.SetLive("effort", "high")

	// Codex's reviewer can decide approvals instead of the human.
	p.SetLive("reviewer", "auto_review")
	p.Send("REVIEW this", nil)
	if got := ev.waitFor(t, "output tool Auto-review"); got != "output tool Auto-review approved (low risk): touch x. Because." {
		t.Errorf("approved review = %q", got)
	}
	if got := ev.waitFor(t, "output error Auto-review"); got != "output error Auto-review denied (low risk): touch x. Because." {
		t.Errorf("denied review = %q", got)
	}
	if got := ev.waitFor(t, "output text"); !strings.HasSuffix(got, "reviewer=auto_review") {
		t.Errorf("reply with the reviewer = %q", got)
	}
	ev.waitFor(t, "status idle")

	// A message during a turn waits for the next one; interrupting ends the turn.
	p.Send("a SLOW one", nil)
	ev.waitFor(t, "output tool")
	p.Send("queued", nil)
	if err := p.Interrupt(); err != nil {
		t.Fatal(err)
	}
	if got := ev.waitFor(t, "output error"); got != "output error Interrupted." {
		t.Errorf("interrupted = %q", got)
	}
	if got := ev.waitFor(t, "output text"); !strings.HasPrefix(got, "output text echo: queued") {
		t.Errorf("queued message = %q", got)
	}

	p.Stop()
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("codex didn't exit")
	}
}

// Without a configured default, an empty setting uses Codex's default model
// and that model's own effort.
func TestCodexModelDefaults(t *testing.T) {
	useFakeCodex(t)
	t.Setenv("FAKE_CODEX_NO_CONFIG", "1")
	ev := newEvents()
	p, err := codexRuntime{}.Start(AgentSpec{Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	p.Send("hi", nil)
	if got := ev.waitFor(t, "output text"); !strings.HasPrefix(got, "output text echo: hi [model=gpt-fake effort=low ") {
		t.Errorf("reply = %q", got)
	}
}

func TestCodexResume(t *testing.T) {
	useFakeCodex(t)
	ev := newEvents()
	p, err := codexRuntime{}.Start(AgentSpec{Dir: t.TempDir(), SessionID: "t-old"}, ev)
	if err != nil {
		t.Fatal(err)
	}
	if got := ev.waitFor(t, "status"); got != "status idle t-old" {
		t.Errorf("resumed = %q", got)
	}
	p.Stop()

	// A session that's gone: say so, and start a new one.
	ev = newEvents()
	p, err = codexRuntime{}.Start(AgentSpec{Dir: t.TempDir(), SessionID: "missing"}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if got := ev.waitFor(t, "output error"); !strings.Contains(got, "couldn't resume session missing") {
		t.Errorf("notice = %q", got)
	}
	if got := ev.waitFor(t, "status"); got != "status idle fake-thread" {
		t.Errorf("new session = %q", got)
	}
}

func TestCodexSessionsAndSettings(t *testing.T) {
	useFakeCodex(t)
	sessions, total := codexRuntime{}.Sessions(t.TempDir(), 10)
	if total != 2 || len(sessions) != 2 || sessions[0].ID != "t-old" || sessions[0].Title != "Old work" ||
		!slices.Equal(sessions[0].Recent, []string{"you: Fix the build please"}) {
		t.Errorf("sessions = %+v (of %d)", sessions, total)
	}
	if len(sessions) == 2 && !slices.Equal(sessions[1].Recent, []string{"adam via chit: Run the tests"}) {
		t.Errorf("a chit delivery's preview = %q", sessions[1].Recent)
	}
	if v := (codexRuntime{}).Version(); v != "codex-cli 9.9.9" {
		t.Errorf("version = %q", v)
	}
	settings := map[string]Setting{}
	for _, s := range (codexRuntime{}).Settings() {
		settings[s.Key] = s
	}
	if m := settings["model"].Options; !slices.Equal(m, []string{"", "gpt-fake"}) {
		t.Errorf("models = %q", m)
	}
	if e := settings["effort"].Options; !slices.Equal(e, []string{"", "low", "high"}) {
		t.Errorf("efforts = %q", e)
	}
	for _, k := range []string{"model", "effort", "approval_policy", "reviewer", "sandbox", "network"} {
		if !settings[k].Live {
			t.Errorf("%s isn't live", k)
		}
	}
	if settings["instructions"].Live {
		t.Error("instructions are live")
	}
}

func TestUnwrapShell(t *testing.T) {
	for in, want := range map[string]string{
		"/run/current-system/sw/bin/bash -lc 'touch probe.txt'": "touch probe.txt",
		`/bin/bash -lc "sed -n '1,240p' x"`:                     "sed -n '1,240p' x",
		`/bin/zsh -lc 'echo '\''hi'\'''`:                        "echo 'hi'",
		"git status":                                            "git status",
		"/usr/bin/bash -lc ls":                                  "ls",
	} {
		if got := unwrapShell(in); got != want {
			t.Errorf("unwrapShell(%q) = %q, want %q", in, got, want)
		}
	}
}

// Codex's questions reach the human, their answers go back by question ID,
// commands may be allowed for the session, and a message can join a turn.
func TestCodexQuestionsAndSteering(t *testing.T) {
	useFakeCodex(t)
	ev := &approvalEvents{events: newEvents(), got: make(chan ApprovalRequest, 4)}
	p, err := codexRuntime{}.Start(AgentSpec{ID: "a1", Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()

	p.Send("ASK me", nil)
	r := <-ev.got
	if r.Kind != "question" || len(r.Questions) != 2 || r.Questions[0].ID != "color" || r.Questions[0].Other ||
		!r.Questions[1].Other || !r.Questions[1].Secret {
		t.Fatalf("question = %+v", r)
	}
	p.Answer(r.ID, Answer{Allow: true, Answers: map[string][]string{"color": {"Red"}, "name": {"Ada"}}})
	if got := ev.waitFor(t, "output text"); !strings.Contains(got, `answers: {"answers":{"color":{"answers":["Red"]},"name":{"answers":["Ada"]}}}`) {
		t.Errorf("answers = %q", got)
	}

	// A note with answers is told to Codex in the turn.
	p.Send("ASK and STAY", nil)
	r = <-ev.got
	p.Answer(r.ID, Answer{Allow: true, Note: "blue would do too", Answers: map[string][]string{"color": {"Red"}}})
	if got := ev.waitFor(t, "output text steered"); got != "output text steered: [chit] With their answers, the human said:\nblue would do too" {
		t.Errorf("note with answers = %q", got)
	}
	ev.waitFor(t, "status idle")

	p.Send("a TOOL", nil)
	r = <-ev.got
	if r.Kind != "tool" || !r.Session {
		t.Fatalf("approval = %+v", r)
	}
	p.Answer(r.ID, Answer{Allow: true, Session: true})
	if got := ev.waitFor(t, "output text"); !strings.HasPrefix(got, "output text decision: acceptForSession") {
		t.Errorf("for the session = %q", got)
	}

	// Steering a turn under way, and with none (it starts one). The slow
	// turn is under way once its tool shows (a "working" status may be the
	// last turn's).
	ev.waitFor(t, "status idle")
	p.Send("be SLOW", nil)
	ev.waitFor(t, "output tool")
	if err := p.Steer("hurry", "1", nil); err != nil {
		t.Fatal(err)
	}
	if got := ev.waitFor(t, "output text"); got != "output text steered: hurry" {
		t.Errorf("steered = %q", got)
	}
	ev.waitFor(t, "status idle")
	if err := p.Steer("now", "2", nil); err != errNoTurn {
		t.Errorf("steering between turns: %v", err)
	}
}

// approvalEvents passes on approval requests whole.
type approvalEvents struct {
	*events
	got chan ApprovalRequest
}

func (e *approvalEvents) Approval(r ApprovalRequest) { e.got <- r }

// Codex's limits come at start and as they change, the context after each
// turn, and a usage limit as a notice of when it resets.
func TestCodexUsage(t *testing.T) {
	useFakeCodex(t)
	ev := newEvents()
	p, err := codexRuntime{}.Start(AgentSpec{ID: "a1", Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if got := ev.waitFor(t, "usage"); got != `usage {"limits":[{"name":"5-hour","used_percent":25,"resets_at":1796233800},{"name":"Weekly","used_percent":60,"resets_at":1796353200}]}` {
		t.Errorf("limits at start = %s", got)
	}
	p.Send("hi", nil)
	if got := ev.waitFor(t, "usage"); got != `usage {"context":{"used":51000,"max":272000}}` {
		t.Errorf("context = %s", got)
	}
	ev.waitFor(t, "status idle")
	p.Send("hit the LIMIT", nil)
	if got := ev.waitFor(t, "usage"); !strings.Contains(got, `{"name":"5-hour","used_percent":100,"resets_at":1796233900,"blocked":true}`) {
		t.Errorf("limits updated = %s", got)
	}
	if got := ev.waitFor(t, "notice"); got != "notice limit Codex's 5-hour limit is reached. until=1796233900" {
		t.Errorf("limit notice = %s", got)
	}
}

func TestCodexProbeLimits(t *testing.T) {
	useFakeCodex(t)
	l, err := codexRuntime{}.ProbeLimits(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(l)
	if string(b) != `{"runtime":"codex","account":"ada@example.com","plan":"pro","limits":[{"name":"5-hour","used_percent":25,"resets_at":1796233800},{"name":"Weekly","used_percent":60,"resets_at":1796353200}]}` {
		t.Errorf("probe = %s", b)
	}
}

func TestCodexPlan(t *testing.T) {
	useFakeCodex(t)
	ev := newEvents()
	p, err := codexRuntime{}.Start(AgentSpec{ID: "a1", Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	p.Send("STEPS", nil)
	if got := ev.waitFor(t, "live"); got != `live {"todos":[{"text":"Read the code","status":"completed"},{"text":"Fix it","status":"in_progress"},{"text":"Test","status":"pending"}],"tasks":null}` {
		t.Errorf("plan = %s", got)
	}
}

// liveTasks reads the tasks of a live event.
func liveTasks(t *testing.T, ev string) []Task {
	t.Helper()
	var l Live
	if err := json.Unmarshal([]byte(strings.TrimPrefix(ev, "live ")), &l); err != nil {
		t.Fatalf("live event %q: %v", ev, err)
	}
	return l.Tasks
}

// until returns the events up to the first that starts with prefix.
func (e *events) until(t *testing.T, prefix string) []string {
	t.Helper()
	var got []string
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-e.ch:
			got = append(got, ev)
			if strings.HasPrefix(ev, prefix) {
				return got
			}
		case <-deadline:
			t.Fatalf("no event starting with %q after %q", prefix, got)
		}
	}
}

// A command from an earlier turn that ends as Codex works (it may have read
// how it ended with write_stdin) is told in that turn, not in a turn of its
// own after (issue #20).
func TestCodexWakeInTurn(t *testing.T) {
	useFakeCodex(t)
	defer func(w, s time.Duration) { wakeDelay, steerDelay = w, s }(wakeDelay, steerDelay)
	wakeDelay, steerDelay = 50*time.Millisecond, 20*time.Millisecond
	ev := newEvents()
	p, err := codexRuntime{}.Start(AgentSpec{ID: "a1", Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	ev.waitFor(t, "status idle")
	p.Send("LATESTART the checks", nil)
	ev.waitFor(t, "status background")
	// The next turn: the check ends as Codex works.
	p.Send("SLOW COLLECT the results", nil)
	// The note joins the turn, and the human sees that it did (in either
	// order).
	var notice, got string
	idle := false
	for timeout := time.After(5 * time.Second); notice == "" || got == ""; {
		select {
		case e := <-ev.ch:
			switch {
			case strings.HasPrefix(e, "notice"):
				notice = e
			case strings.HasPrefix(e, "output text steered:"):
				got = e
			case strings.HasPrefix(e, "status idle"):
				idle = true
			}
		case <-timeout:
			t.Fatalf("notice %q, steered %q", notice, got)
		}
	}
	if notice != "notice wake Told Codex, in its turn, that background work finished: command lake build (exit 1) until=0" {
		t.Errorf("notice = %q", notice)
	}
	if !strings.HasPrefix(got, "output text steered: [chit] Background work you started in an earlier turn has finished, as you work (if you've read how it ended already, with write_stdin, there's nothing new here).\n\nBackground command finished (exit 1): lake build\n\nOutput tail:\nerror: unsolved goals") {
		t.Errorf("steered = %q", got)
	}
	if !idle {
		ev.waitFor(t, "status idle")
	}
	// And no turn of its own after.
	quiet := time.After(300 * time.Millisecond)
	for done := false; !done; {
		select {
		case e := <-ev.ch:
			if strings.Contains(e, "Background work") || strings.HasPrefix(e, "status working") {
				t.Errorf("after the turn: %q", e)
			}
		case <-quiet:
			done = true
		}
	}
}

// Commands that run on while Codex goes on, and subagents, show as tasks;
// when they finish after Codex's turn, Codex is told, which starts a turn.
func TestCodexBackgroundWork(t *testing.T) {
	useFakeCodex(t)
	wakeDelay = 50 * time.Millisecond
	defer func() { wakeDelay = 1500 * time.Millisecond }()
	ev := newEvents()
	p, err := codexRuntime{}.Start(AgentSpec{ID: "a1", Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	ev.waitFor(t, "status idle")

	// A command that has run a while when Codex goes on is in the background.
	p.Send("start the BACKGROUND server", nil)
	tasks := liveTasks(t, ev.waitFor(t, "live"))
	if len(tasks) != 1 || tasks[0].ID != "bg1" || tasks[0].Kind != "shell" || tasks[0].Description != "npm run dev" ||
		!tasks[0].Background || tasks[0].Status != "running" {
		t.Fatalf("background command = %+v", tasks)
	}
	// The turn ends with another command running: it runs on too, until
	// Codex says its terminal is gone.
	tasks = liveTasks(t, ev.waitFor(t, "live"))
	if len(tasks) != 2 || tasks[1].ID != "gone1" || tasks[1].Status != "running" {
		t.Fatalf("at the end of the turn = %+v", tasks)
	}
	ev.waitFor(t, "status background")
	var ended []Task
	for len(ended) < 2 {
		ended = nil
		for _, task := range liveTasks(t, ev.waitFor(t, "live")) {
			if task.Status != "running" {
				ended = append(ended, task)
			}
		}
	}
	for _, task := range ended {
		switch task.ID {
		case "bg1":
			if task.Status != "completed" || task.Summary != "exit 0: ready" || task.Ended == 0 {
				t.Errorf("finished command = %+v", task)
			}
		case "gone1":
			if task.Status != "stopped" {
				t.Errorf("gone command = %+v", task)
			}
		}
	}
	// Codex is told of the one that finished, and the human sees that.
	if got := ev.waitFor(t, "notice"); got != "notice wake Told Codex that background work finished: command npm run dev (exit 0) until=0" {
		t.Errorf("wake notice = %q", got)
	}
	got := ev.waitFor(t, "output text")
	if !strings.HasPrefix(got, "output text echo: [chit] Background work you started has finished.\n\nBackground command finished (exit 0): npm run dev\n\nOutput tail:\ncompiling\nready [") {
		t.Errorf("wake = %q", got)
	}
	// The ended tasks went as the turn started.
	ev.waitFor(t, "status idle")

	// A subagent: its work is its task's progress, not the agent's.
	p.Send("use a SUBAGENT", nil)
	evs := ev.until(t, "approval")
	var sawTask, sawProgress, sawLine bool
	for _, e := range evs {
		switch {
		case e == "output tool Subagent: helper":
			sawLine = true
		case strings.HasPrefix(e, "live "):
			for _, task := range liveTasks(t, e) {
				if task.ID == "child-1" && task.Kind == "agent" && task.Description == "helper" && task.Status == "running" {
					sawTask = true
					sawProgress = sawProgress || task.Progress == "Shell: echo hi from child"
				}
			}
		case strings.Contains(e, "hi from child"), strings.HasPrefix(e, "usage"), e == "status working child-1":
			t.Errorf("a subagent's event reached the agent: %q", e)
		}
	}
	if !sawTask || !sawProgress || !sawLine {
		t.Errorf("subagent task = %v, progress = %v, line = %v, in %q", sawTask, sawProgress, sawLine, evs)
	}
	ap := evs[len(evs)-1]
	if ap != `approval codex-101 Shell {"command":"touch y","cwd":"/w","subagent":"helper"}` {
		t.Errorf("subagent's approval = %q", ap)
	}
	if err := p.Answer("codex-101", Answer{Allow: true}); err != nil {
		t.Fatal(err)
	}
	ev.waitFor(t, "status background")
	for {
		tasks := liveTasks(t, ev.waitFor(t, "live"))
		if len(tasks) == 1 && tasks[0].Status == "completed" {
			if tasks[0].Summary != "hi from child, accept" {
				t.Errorf("finished subagent = %+v", tasks[0])
			}
			break
		}
	}
	if got := ev.waitFor(t, "notice"); got != "notice wake Told Codex that background work finished: subagent helper (completed) until=0" {
		t.Errorf("wake notice = %q", got)
	}
	got = ev.waitFor(t, "output text")
	if !strings.HasPrefix(got, "output text echo: [chit] Background work you started has finished.\n\nSubagent completed: helper\n\nIt said:\nhi from child, accept [") {
		t.Errorf("wake = %q", got)
	}
}

// Questions asked without waiting (request_user_input_async) come as an
// async question card, with the message's text before it; the agent isn't
// held up.
func TestCodexAsyncQuestions(t *testing.T) {
	useFakeCodex(t)
	ev := &approvalEvents{events: newEvents(), got: make(chan ApprovalRequest, 4)}
	p, err := codexRuntime{}.Start(AgentSpec{ID: "a1", Dir: t.TempDir()}, ev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	p.Send("ASYNCQ please", nil)
	if got := ev.waitFor(t, "output text"); got != "output text A question for you." {
		t.Errorf("text = %q", got)
	}
	var r ApprovalRequest
	select {
	case r = <-ev.got:
	case <-time.After(5 * time.Second):
		t.Fatal("no question")
	}
	if !r.Async || r.Kind != "question" || len(r.Questions) != 2 || r.Questions[0].ID != "0" || r.Questions[0].Question != "Which approach?" ||
		len(r.Questions[0].Options) != 2 || r.Questions[0].Options[1].Label != "Careful" || !r.Questions[1].Other || len(r.Questions[1].Options) != 0 {
		t.Errorf("question = %+v", r)
	}
	// The turn goes on to its end: nothing waits.
	ev.waitFor(t, "status idle")
}

// chit's own MCP tools are approved in Codex's configuration, so Codex doesn't
// review each call (issue #9).
func TestCodexMCPConfigApproves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	os.WriteFile(path, []byte(`{"mcpServers":{"chit":{"type":"stdio","command":"/bin/chit","args":["mcp"],"env":{"CHIT_HUB":"h"}}}}`), 0o600)
	cfg, err := codexMCPConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	chit := cfg["mcp_servers"].(map[string]any)["chit"].(map[string]any)
	if chit["default_tools_approval_mode"] != "approve" || chit["command"] != "/bin/chit" {
		t.Errorf("chit's server: %v", chit)
	}
}
