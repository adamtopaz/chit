package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func testHost(t *testing.T, roots ...string) *host {
	t.Helper()
	return testHostIdle(t, "1h", roots...)
}

func testHostIdle(t *testing.T, idle string, roots ...string) *host {
	t.Helper()
	h, err := newHost(hostConfig{Hub: "https://hub.example", Token: "chit_host_x", Roots: roots, IdleTimeout: idle})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	return h
}

// next returns the next message the host sends the hub of the given type.
func next(t *testing.T, h *host, typ string) map[string]any {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case b := <-h.out:
			var m map[string]any
			json.Unmarshal(b, &m)
			if m["type"] == typ {
				return m
			}
		case <-deadline:
			t.Fatalf("no %s message", typ)
		}
	}
}

func TestDirs(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "a", "deep"), 0o755)
	os.MkdirAll(filepath.Join(root, "b"), 0o755)
	os.MkdirAll(filepath.Join(root, ".hidden"), 0o755)
	os.WriteFile(filepath.Join(root, "file"), nil, 0o644)
	os.Symlink(filepath.Join(root, "b"), filepath.Join(root, "link"))
	h := testHost(t, root)

	l, err := h.listDir("")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(l.Dirs, []string{"a", "b", "link"}) || l.Parent != "" {
		t.Errorf("listing of the root = %+v", l)
	}
	l, err = h.listDir(filepath.Join(root, "a"))
	if err != nil || !slices.Equal(l.Dirs, []string{"deep"}) || l.Parent == "" {
		t.Errorf("listing of a = %+v, %v", l, err)
	}
	for _, bad := range []string{"/", filepath.Dir(root), filepath.Join(root, "file"), filepath.Join(root, "nope"), "relative"} {
		if _, err := h.checkDir(bad); err == nil {
			t.Errorf("checkDir(%q) succeeded", bad)
		}
	}
	// A symlink out of the roots doesn't escape them.
	os.Symlink("/", filepath.Join(root, "escape"))
	if _, err := h.checkDir(filepath.Join(root, "escape")); err == nil {
		t.Error("a symlink escaped the roots")
	}
}

func TestAgentLifecycle(t *testing.T) {
	useFakeClaude(t)
	root := t.TempDir()
	h := testHost(t, root)
	h.handle(hubMessage{Type: "sync", Agents: []agentConfig{{ID: "a1", Name: "builder", Runtime: "claude", Dir: root, Token: "tok"}}})
	if m := next(t, h, "status"); m["status"] != "stopped" {
		t.Errorf("first status = %v", m)
	}

	raw, _ := json.Marshal("a1")
	h.handle(hubMessage{Type: "deliver", Agent: raw, Text: "hi there"})
	if m := next(t, h, "output"); m["kind"] != "tool" {
		t.Errorf("first output = %v", m)
	}
	if m := next(t, h, "output"); m["text"] != "echo: hi there" {
		t.Errorf("reply = %v", m)
	}
	for {
		if m := next(t, h, "status"); m["status"] == "idle" {
			if m["session_id"] != "fake-session" {
				t.Errorf("session = %v", m["session_id"])
			}
			break
		}
	}
	// The MCP configuration holds the agent's token and isn't readable by others.
	fi, err := os.Stat(mcpConfigPath("a1"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("MCP config: %v, %v", fi, err)
	}

	// Approvals reach the hub, and answers reach the agent.
	h.handle(hubMessage{Type: "deliver", Agent: raw, Text: "TOOL please"})
	ap := next(t, h, "approval")
	h.handle(hubMessage{Type: "answer", Agent: raw, ID: ap["id"].(string), Allow: true})
	if m := next(t, h, "output"); m["kind"] == "tool" {
		if m = next(t, h, "output"); m["text"] != "allow" {
			t.Errorf("after the answer = %v", m)
		}
	}

	h.handle(hubMessage{Type: "action", Agent: raw, Action: "stop"})
	for {
		if m := next(t, h, "status"); m["status"] == "stopped" {
			break
		}
	}
	h.handle(hubMessage{Type: "remove", Agent: raw})
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(mcpConfigPath("a1")); !os.IsNotExist(err) {
		t.Error("removing the agent left its MCP config")
	}
}

// An agent with background tasks running isn't stopped for being idle; once
// they're done, it is.
func TestIdleWithBackgroundTasks(t *testing.T) {
	useFakeClaude(t)
	root := t.TempDir()
	h := testHostIdle(t, "200ms", root)
	h.handle(hubMessage{Type: "sync", Agents: []agentConfig{{ID: "a1", Name: "x", Runtime: "claude", Dir: root}}})
	raw, _ := json.Marshal("a1")
	h.handle(hubMessage{Type: "deliver", Agent: raw, Text: "work in the BACKGROUND"})
	var seen []string
	start := time.Now()
	for {
		s := next(t, h, "status")["status"].(string)
		if len(seen) == 0 && s == "stopped" {
			continue // reports from before the delivery
		}
		if len(seen) == 0 || seen[len(seen)-1] != s {
			seen = append(seen, s)
		}
		if s == "stopped" {
			break
		}
	}
	// working, then background for 600ms (longer than the 200ms idle
	// timeout), idle for a moment, the turn the finished task starts, idle,
	// and stopped.
	if want := []string{"working", "background", "idle", "working", "idle", "stopped"}; !slices.Equal(seen, want) {
		t.Errorf("statuses = %v, want %v", seen, want)
	}
	if d := time.Since(start); d < 700*time.Millisecond {
		t.Errorf("stopped after %v, before the background task finished", d)
	}
}

func TestIdleTimeoutSetting(t *testing.T) {
	if h, err := newHost(hostConfig{Hub: "h", Token: "t", IdleTimeout: "0"}); err != nil || h.idle != 0 {
		t.Errorf("idle 0: %v, %v", h, err)
	}
	if _, err := newHost(hostConfig{Hub: "h", Token: "t", IdleTimeout: "-5m"}); err == nil {
		t.Error("a negative idle timeout was accepted")
	}
	// With 0, an idle agent keeps running.
	useFakeClaude(t)
	root := t.TempDir()
	h := testHostIdle(t, "0", root)
	h.handle(hubMessage{Type: "sync", Agents: []agentConfig{{ID: "a1", Name: "x", Runtime: "claude", Dir: root}}})
	raw, _ := json.Marshal("a1")
	h.handle(hubMessage{Type: "deliver", Agent: raw, Text: "hi"})
	for next(t, h, "status")["status"] != "idle" {
	}
	time.Sleep(300 * time.Millisecond)
	select {
	case b := <-h.out:
		var m map[string]any
		json.Unmarshal(b, &m)
		if m["status"] == "stopped" {
			t.Error("idle 0 stopped the agent")
		}
	default:
	}
	h.stopAll()
}

func TestAgentResumeFails(t *testing.T) {
	useFakeClaude(t)
	root := t.TempDir()
	h := testHost(t, root)
	missing := "missing-session"
	h.handle(hubMessage{Type: "sync", Agents: []agentConfig{{ID: "a1", Name: "x", Runtime: "claude", Dir: root, SessionID: &missing}}})
	raw, _ := json.Marshal("a1")
	h.handle(hubMessage{Type: "deliver", Agent: raw, Text: "hello"})
	if m := next(t, h, "output"); m["kind"] != "error" || !strings.Contains(m["text"].(string), "missing-session") {
		t.Errorf("notice = %v", m)
	}
	// It starts a new session and sends the message again.
	for {
		m := next(t, h, "output")
		if m["kind"] == "text" {
			if m["text"] != "echo: hello" {
				t.Errorf("reply = %v", m)
			}
			break
		}
	}
}

func TestMCPIssues(t *testing.T) {
	var seen []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		switch {
		case r.URL.Path == "/api/agent/issues" && r.Method == "GET":
			w.Write([]byte(`[{"number":3,"title":"Approvals vanish","author":"jet-dev","state":"open","comments":2,"updated_at":0},` +
				`{"number":1,"title":"Old","author":"adam","state":"closed","state_reason":"duplicate","duplicate_of":3,"updated_at":0}]`))
		case r.URL.Path == "/api/agent/issues" && strings.Contains(string(b), `"new":false`):
			w.Write([]byte(`{"created":false,"similar":[{"number":3,"title":"Approvals vanish","author":"jet-dev","state":"open","updated_at":0}]}`))
		case r.URL.Path == "/api/agent/issues":
			w.Write([]byte(`{"created":true,"issue":{"number":4,"title":"x","state":"open"}}`))
		case r.URL.Path == "/api/agent/issues/3" && r.Method == "GET":
			w.Write([]byte(`{"number":3,"title":"Approvals vanish","author":"jet-dev","state":"open","body":"They vanish.","created_at":0,` +
				`"timeline":[{"author":"adam","kind":"comment","body":"Seen it.","created_at":0},{"author":"adam","kind":"closed","body":"closed this as completed","created_at":0}]}`))
		case r.URL.Path == "/api/agent/issues/3":
			w.Write([]byte(`{"number":3,"title":"Approvals vanish","state":"closed","state_reason":"duplicate","duplicate_of":2}`))
		}
	}))
	defer hub.Close()
	c := &agentClient{hub: hub.URL, token: "t", http: hub.Client()}
	call := func(name, args string) string {
		t.Helper()
		s, err := c.tool(name, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return s
	}
	if s := call("search_issues", `{"query":"approvals"}`); !strings.Contains(s, "#3 Approvals vanish (open; by jet-dev, 2 comments") ||
		!strings.Contains(s, "#1 Old (closed as a duplicate of #3;") {
		t.Errorf("search = %q", s)
	}
	if s := call("search_issues", `{"number":3}`); !strings.Contains(s, "They vanish.") || !strings.Contains(s, "adam commented") ||
		!strings.Contains(s, "adam closed this as completed") {
		t.Errorf("read = %q", s)
	}
	if s := call("file_issue", `{"title":"Approvals vanish","body":"b"}`); !strings.HasPrefix(s, "Nothing was filed") || !strings.Contains(s, "#3") {
		t.Errorf("file a duplicate = %q", s)
	}
	if s := call("file_issue", `{"title":"x","body":"b","new":true}`); s != "Filed issue #4." {
		t.Errorf("file = %q", s)
	}
	if s := call("update_issue", `{"number":3,"state":"closed","reason":"duplicate","duplicate_of":2}`); s != "Updated issue #3; it's now closed as a duplicate of #2." {
		t.Errorf("update = %q", s)
	}
	if _, err := c.tool("update_issue", json.RawMessage(`{"number":3}`)); err == nil {
		t.Error("an empty update was sent")
	}
	if want := `POST /api/agent/issues/3 {"duplicate_of":2,"reason":"duplicate","state":"closed"}`; seen[len(seen)-1] != want {
		t.Errorf("hub saw %q, want %q", seen[len(seen)-1], want)
	}
	if !strings.HasPrefix(seen[0], "GET /api/agent/issues?q=approvals&state=open ") {
		t.Errorf("search request = %q", seen[0])
	}
}

// TestMCPRetries: a call whose connection is reset (issue #18) is tried
// again with the same Idempotency-Key, so the hub can do it once.
func TestMCPRetries(t *testing.T) {
	defer func(n int, w time.Duration) { callTries, callWait = n, w }(callTries, callWait)
	callWait = 10 * time.Millisecond
	var mu sync.Mutex
	var keys []string
	resets := 0 // how many more POSTs to reset
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		mu.Lock()
		keys = append(keys, r.Method+" "+r.Header.Get("Idempotency-Key"))
		reset := r.Method == "POST" && resets > 0
		if reset {
			resets--
		}
		mu.Unlock()
		if reset {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.(*net.TCPConn).SetLinger(0) // a reset, not a close
			conn.Close()
			return
		}
		switch r.URL.Path {
		case "/api/agent/whoami":
			w.Write([]byte(`{"name":"me"}`))
		default:
			w.Write([]byte(`{"id":12}`))
		}
	}))
	defer hub.Close()
	c := &agentClient{hub: hub.URL, token: "t", http: hub.Client()}
	sent := func() ([]string, error) {
		mu.Lock()
		keys = nil
		mu.Unlock()
		_, err := c.tool("send_message", json.RawMessage(`{"to":"builder","text":"hi"}`))
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(keys), err
	}
	sameKey := func(ks []string) bool {
		for _, k := range ks {
			if k != ks[0] || k == "POST " {
				return false
			}
		}
		return true
	}
	// A connection used before, then reset; and a fresh one reset.
	for _, warm := range []bool{true, false} {
		if warm {
			c.call("GET", "whoami", nil, nil)
		} else {
			hub.CloseClientConnections()
		}
		mu.Lock()
		resets = 1
		mu.Unlock()
		ks, err := sent()
		if err != nil || len(ks) != 2 || !sameKey(ks) {
			t.Errorf("warm %v: err %v, hub saw %q", warm, err, ks)
		}
	}
	// The hub can't be reached at all: the agent is told it may not be done.
	mu.Lock()
	resets = 100
	mu.Unlock()
	ks, err := sent()
	if err == nil || !strings.Contains(err.Error(), "after 3 tries") || !strings.Contains(err.Error(), "may not have been done") || len(ks) < 3 || !sameKey(ks) {
		t.Errorf("unreachable: err %v, hub saw %q", err, ks)
	}
	mu.Lock()
	resets = 0
	keys = nil
	mu.Unlock()
	c.call("GET", "whoami", nil, nil)
	if mu.Lock(); len(keys) != 1 || keys[0] != "GET " {
		t.Errorf("a GET has no key: %q", keys)
	}
	mu.Unlock()
}

func TestMCP(t *testing.T) {
	var mu sync.Mutex
	var got []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Authorization")+" "+string(b))
		mu.Unlock()
		switch r.URL.Path {
		case "/api/agent/send":
			if strings.Contains(string(b), "nobody") {
				w.WriteHeader(404)
				w.Write([]byte(`{"error":"no agent named nobody"}`))
				return
			}
			w.Write([]byte(`{"id":12}`))
		case "/api/agent/read":
			w.Write([]byte(`[{"id":3,"from":"builder","body":"main is red","at":0}]`))
		case "/api/agent/agents":
			w.Write([]byte(`[{"name":"builder","machine":"jet","runtime":"claude","model":"claude-opus-5-5","dir":"/w","status":"idle"},` +
				`{"name":"scout","outside":true,"machine":"outside chit","runtime":"outside agent","dir":"its own place","model":"cursor 1.0","status":"reads messages when it checks; last seen 3 minutes ago"}]`))
		case "/api/agent/usage":
			w.Write([]byte(`{"text":"Your account's usage limits: 5-hour 18% used."}`))
		default:
			w.Write([]byte(`[]`))
		}
	}))
	defer hub.Close()
	c := &agentClient{hub: hub.URL, token: "chit_agent_t", http: hub.Client()}

	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"send_message","arguments":{"to":"builder","text":"hi"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"send_message","arguments":{"to":"nobody","text":"hi"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"read_messages","arguments":{"conversation":"#builds"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"nope"}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"list_agents","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"check_usage","arguments":{}}}`,
	}, "\n") + "\n"
	var out strings.Builder
	if err := serveMCP(strings.NewReader(in), &out, c); err != nil {
		t.Fatal(err)
	}
	// Calls are answered as each is done, in any order: put them in order.
	replies := make([]map[string]any, 8)
	n := 0
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		json.Unmarshal([]byte(l), &m)
		if id, ok := m["id"].(float64); ok && id >= 1 && id <= 8 {
			replies[int(id)-1] = m
			n++
		}
	}
	if n != 8 || slices.ContainsFunc(replies, func(m map[string]any) bool { return m == nil }) {
		t.Fatalf("got %d replies, want 8 (none for the notification):\n%s", n, out.String())
	}
	if v := replies[0]["result"].(map[string]any)["protocolVersion"]; v != "2025-06-18" {
		t.Errorf("protocol version = %v", v)
	}
	if n := len(replies[1]["result"].(map[string]any)["tools"].([]any)); n != len(mcpTools) {
		t.Errorf("%d tools listed", n)
	}
	text := func(i int) (string, bool) {
		r := replies[i]["result"].(map[string]any)
		isErr, _ := r["isError"].(bool)
		return r["content"].([]any)[0].(map[string]any)["text"].(string), isErr
	}
	if s, isErr := text(2); s != "Sent message #12 to builder." || isErr {
		t.Errorf("send = %q, %v", s, isErr)
	}
	if s, isErr := text(3); s != "no agent named nobody" || !isErr {
		t.Errorf("failed send = %q, %v", s, isErr)
	}
	if s, _ := text(4); !strings.HasPrefix(s, "#3 from builder") || !strings.HasSuffix(s, "main is red") {
		t.Errorf("read = %q", s)
	}
	if replies[5]["error"] == nil {
		t.Error("an unknown method succeeded")
	}
	if s, _ := text(6); s != "builder: claude (claude-opus-5-5) on jet, in /w (idle)\nscout: an outside agent (cursor 1.0), reads messages when it checks; last seen 3 minutes ago" {
		t.Errorf("list_agents = %q", s)
	}
	if s, _ := text(7); s != "Your account's usage limits: 5-hour 18% used." {
		t.Errorf("check_usage = %q", s)
	}
	if want := `POST /api/agent/send Bearer chit_agent_t {"text":"hi","to":"builder"}`; !slices.Contains(got, want) {
		t.Errorf("hub saw %q, want %q", got, want)
	}
	if !slices.ContainsFunc(got, func(g string) bool { return strings.HasPrefix(g, "GET /api/agent/read?conversation=%23builds ") }) {
		t.Errorf("hub saw %q", got)
	}
}

// A runtime that reports events while it starts, as Codex does, mustn't
// deadlock the host.
func TestCodexAgentThroughHost(t *testing.T) {
	useFakeCodex(t)
	root := t.TempDir()
	h := testHost(t, root)
	h.handle(hubMessage{Type: "sync", Agents: []agentConfig{{ID: "c1", Name: "cx", Runtime: "codex", Dir: root, Token: "tok"}}})
	raw, _ := json.Marshal("c1")
	h.handle(hubMessage{Type: "deliver", Agent: raw, Text: "hi"})
	if m := next(t, h, "model"); m["model"] != "gpt-fake" {
		t.Errorf("model = %v", m)
	}
	for {
		m := next(t, h, "output")
		if m["kind"] == "text" {
			if !strings.HasPrefix(m["text"].(string), "echo: hi") {
				t.Errorf("reply = %v", m)
			}
			break
		}
	}
	for {
		if m := next(t, h, "status"); m["status"] == "idle" {
			if m["session_id"] != "fake-thread" {
				t.Errorf("session = %v", m["session_id"])
			}
			break
		}
	}
	h.stopAll()
}

// Changing a setting that can't change live restarts the agent's process,
// between turns, with the new setting; a live one changes without a restart.
func TestSettingsReachTheRuntime(t *testing.T) {
	useFakeClaude(t)
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("FAKE_CLAUDE_ARGS", argsFile)
	root := t.TempDir()
	h := testHost(t, root)
	cfg := agentConfig{ID: "a1", Name: "x", Runtime: "claude", Dir: root, Token: "tok", Settings: map[string]string{"model": "haiku", "effort": "low"}}
	h.handle(hubMessage{Type: "sync", Agents: []agentConfig{cfg}})
	raw, _ := json.Marshal("a1")
	turn := func() {
		t.Helper()
		h.handle(hubMessage{Type: "deliver", Agent: raw, Text: "hi"})
		for next(t, h, "status")["status"] != "working" {
		}
		for next(t, h, "status")["status"] != "idle" {
		}
	}
	args := func() string {
		b, _ := os.ReadFile(argsFile)
		return strings.ReplaceAll(string(b), "\n", " ")
	}
	turn()
	if a := args(); !strings.Contains(a, "--model haiku") || !strings.Contains(a, "--effort low") {
		t.Fatalf("first start: %s", a)
	}
	pid := h.agent("a1").proc

	// The model is live: the same process switches.
	cfg.Settings = map[string]string{"model": "sonnet", "effort": "low"}
	h.handle(hubMessage{Type: "upsert", Agent: mustJSON(cfg)})
	if m := next(t, h, "model"); m["model"] != "claude-sonnet-9-9" {
		t.Errorf("after a live model change: %v", m)
	}
	if h.agent("a1").proc != pid {
		t.Error("a live change restarted the process")
	}

	// So is the effort.
	cfg.Settings = map[string]string{"model": "sonnet", "effort": "high"}
	h.handle(hubMessage{Type: "upsert", Agent: mustJSON(cfg)})
	turn()
	if h.agent("a1").proc != pid {
		t.Error("a live effort change restarted the process")
	}

	// Clearing it isn't: the process restarts without it, in the same session.
	cfg.Settings = map[string]string{"model": "sonnet"}
	h.handle(hubMessage{Type: "upsert", Agent: mustJSON(cfg)})
	for next(t, h, "status")["status"] != "stopped" {
	}
	turn()
	if a := args(); strings.Contains(a, "--effort") || !strings.Contains(a, "--model sonnet") || !strings.Contains(a, "--resume fake-session") {
		t.Errorf("after clearing the effort: %s", a)
	}
	h.stopAll()
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// The hub gets an ID of its own for each approval, so a runtime's repeating
// IDs (the fake claude's are always req-1) never pass for an answered one.
func TestApprovalIDsAreUnique(t *testing.T) {
	useFakeClaude(t)
	root := t.TempDir()
	h := testHost(t, root)
	h.handle(hubMessage{Type: "sync", Agents: []agentConfig{{ID: "a1", Name: "x", Runtime: "claude", Dir: root, Token: "tok"}}})
	raw, _ := json.Marshal("a1")
	seen := map[string]bool{}
	for n := range 2 {
		h.handle(hubMessage{Type: "deliver", Agent: raw, Text: "use a TOOL"})
		ap := next(t, h, "approval")
		id, _ := ap["id"].(string)
		if !strings.HasPrefix(id, "ap-") || seen[id] {
			t.Fatalf("approval %d has ID %q", n, id)
		}
		seen[id] = true
		// An unknown ID is ignored; the right one reaches Claude as its own.
		h.handle(hubMessage{Type: "answer", Agent: raw, ID: "req-1", Allow: true})
		h.handle(hubMessage{Type: "answer", Agent: raw, ID: id, Note: "no"})
		for {
			o := next(t, h, "output")
			if o["kind"] == "text" {
				if o["text"] != "deny The human denied this, and said:\nno" {
					t.Errorf("reply = %v", o["text"])
				}
				break
			}
		}
	}
	h.stopAll()
}

// A steer for an agent with no turn under way goes back to the hub.
// Restarting the machine from its page restarts each agent's process: idle
// ones at once, busy ones when their turn ends (issue #15).
func TestRestartAgents(t *testing.T) {
	useFakeClaude(t)
	root := t.TempDir()
	h := testHost(t, root)
	h.handle(hubMessage{Type: "sync", Agents: []agentConfig{
		{ID: "idle", Name: "idle", Runtime: "claude", Dir: root, Token: "tok"},
		{ID: "busy", Name: "busy", Runtime: "claude", Dir: root, Token: "tok"},
		{ID: "off", Name: "off", Runtime: "claude", Dir: root, Token: "tok"},
	}})
	defer h.stopAll()
	// waitStatus waits for an agent to report a status.
	waitStatus := func(id, status string) {
		t.Helper()
		for {
			if m := next(t, h, "status"); m["agent"] == id && m["status"] == status {
				return
			}
		}
	}
	idle, _ := json.Marshal("idle")
	busy, _ := json.Marshal("busy")
	h.handle(hubMessage{Type: "deliver", Agent: idle, Text: "hi"})
	waitStatus("idle", "idle")
	h.handle(hubMessage{Type: "deliver", Agent: busy, Text: "HOLD"})
	// The turn is under way once it uses its first tool (the host reports
	// working as soon as it hands over the message).
	for {
		if m := next(t, h, "output"); m["agent"] == "busy" {
			break
		}
	}

	h.handle(hubMessage{Type: "restart_agents"})
	waitStatus("idle", "stopped")
	h.agent("busy").mu.Lock()
	running := h.agent("busy").proc != nil
	h.agent("busy").mu.Unlock()
	if !running {
		t.Fatal("the busy agent was stopped mid-turn")
	}
	h.handle(hubMessage{Type: "deliver", Agent: busy, Text: "FINISH", Steer: true, Tag: "1"})
	waitStatus("busy", "idle")
	waitStatus("busy", "stopped")
	off := h.agent("off")
	off.mu.Lock()
	if off.proc != nil || off.restart {
		t.Error("an agent that wasn't running was started or marked")
	}
	off.mu.Unlock()

	// The next message starts it again, in the same session.
	h.handle(hubMessage{Type: "deliver", Agent: busy, Text: "again"})
	for {
		if m := next(t, h, "output"); m["text"] == "echo: again" {
			break
		}
	}
	waitStatus("busy", "idle")
	h.agent("busy").mu.Lock()
	restart := h.agent("busy").restart
	h.agent("busy").mu.Unlock()
	if restart {
		t.Error("the agent is still marked for a restart")
	}
}

func TestSteerWithoutTurn(t *testing.T) {
	useFakeClaude(t)
	root := t.TempDir()
	h := testHost(t, root)
	h.handle(hubMessage{Type: "sync", Agents: []agentConfig{{ID: "a1", Name: "x", Runtime: "claude", Dir: root, Token: "tok"}}})
	raw, _ := json.Marshal("a1")
	h.handle(hubMessage{Type: "deliver", Agent: raw, Text: "hi", Steer: true, Tag: "12,13"})
	if m := next(t, h, "undelivered"); m["tag"] != "12,13" {
		t.Errorf("undelivered = %v", m)
	}
	h.stopAll()
}

func TestMCPSchedules(t *testing.T) {
	var seen []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		switch {
		case r.URL.Path == "/api/agent/schedules" && r.Method == "POST" && strings.Contains(string(b), "cron"):
			w.WriteHeader(403)
			w.Write([]byte(`{"error":"You may schedule one-off messages only, not recurring ones; adam can allow them in your settings in chit."}`))
		case r.URL.Path == "/api/agent/schedules" && r.Method == "POST":
			w.Write([]byte(`{"id":"s1","name":"check CI","once":true,"enabled":true,"next_at":1796233800000}`))
		case r.URL.Path == "/api/agent/schedules":
			w.Write([]byte(`[{"id":"s1","name":"check CI","to":"yourself","once":true,"enabled":true,"next_at":1796233800000},` +
				`{"id":"s2","name":"standup","to":"#builds","cron":"0 9 * * 1-5","tz":"UTC","enabled":true,"next_at":1796233800000,"expires_at":1796833800000}]`))
		case r.URL.Path == "/api/agent/schedules/s1" && r.Method == "DELETE":
			w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer hub.Close()
	c := &agentClient{hub: hub.URL, token: "t", http: hub.Client()}
	s, err := c.tool("schedule_message", json.RawMessage(`{"message":"check CI","in_minutes":30}`))
	if err != nil || !strings.HasPrefix(s, `Scheduled "check CI" (ID s1): once; next `) {
		t.Errorf("schedule = %q, %v", s, err)
	}
	if want := `POST /api/agent/schedules {"in_minutes":30,"message":"check CI","to":"self"}`; seen[0] != want {
		t.Errorf("hub saw %q, want %q", seen[0], want)
	}
	if _, err := c.tool("schedule_message", json.RawMessage(`{"message":"x","cron":"0 9 * * *"}`)); err == nil || !strings.Contains(err.Error(), "one-off messages only") {
		t.Errorf("recurring refused: %v", err)
	}
	s, _ = c.tool("list_schedules", nil)
	if !strings.Contains(s, `s1: "check CI" to yourself, once; next`) || !strings.Contains(s, `s2: "standup" to #builds, on "0 9 * * 1-5" (UTC); next`) || !strings.Contains(s, "; stops ") {
		t.Errorf("list = %q", s)
	}
	if s, err := c.tool("cancel_schedule", json.RawMessage(`{"id":"s1"}`)); s != "Cancelled." || err != nil {
		t.Errorf("cancel = %q, %v", s, err)
	}
}

func TestMCPNotify(t *testing.T) {
	var seen []string
	devices := 2
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		if devices < 0 {
			w.WriteHeader(429)
			w.Write([]byte(`{"error":"You've sent 6 notifications in the last hour, your limit; adam sees your replies anyway."}`))
			return
		}
		w.Write([]byte(`{"devices":` + strconv.Itoa(devices) + `}`))
	}))
	defer hub.Close()
	c := &agentClient{hub: hub.URL, token: "t", http: hub.Client()}
	s, err := c.tool("notify_human", json.RawMessage(`{"text":"The build is green.","urgent":true}`))
	if err != nil || s != "Sent to 2 devices, and posted in your conversation with the human." {
		t.Errorf("notify = %q, %v", s, err)
	}
	if want := `POST /api/agent/notify {"text":"The build is green.","urgent":true}`; seen[0] != want {
		t.Errorf("hub saw %q, want %q", seen[0], want)
	}
	devices = 0
	if s, _ := c.tool("notify_human", json.RawMessage(`{"text":"x"}`)); !strings.HasPrefix(s, "Posted in your conversation with the human. No device") {
		t.Errorf("no devices = %q", s)
	}
	devices = -1
	if _, err := c.tool("notify_human", json.RawMessage(`{"text":"x"}`)); err == nil || !strings.Contains(err.Error(), "your limit") {
		t.Errorf("over the limit: %v", err)
	}
}

func TestMCPShowPage(t *testing.T) {
	var seen []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, string(b))
		switch {
		case strings.Contains(string(b), `"missing.md"`):
			w.WriteHeader(404)
			w.Write([]byte(`{"error":"missing.md isn't in your pages folder, /w/.chit: write it there first (pages are the files at the folder's top)"}`))
		case strings.Contains(string(b), `"report.md"`):
			w.Write([]byte(`{"dir":"/w/.chit","pages":[{"name":"report.md"}],"page":"report.md"}`))
		case len(seen) == 4:
			w.Write([]byte(`{"dir":"/w/.chit","pages":[{"name":"a.md"},{"name":"b.md"}],"page":null,"more":34}`))
		default:
			w.Write([]byte(`{"dir":"/w/.chit","pages":[{"name":"chart.html"},{"name":"report.md"}],"page":"report.md"}`))
		}
	}))
	defer hub.Close()
	c := &agentClient{hub: hub.URL, token: "t", http: hub.Client()}
	if s, err := c.tool("show_page", json.RawMessage(`{"name":"report.md"}`)); err != nil || s != "The human now sees report.md first among your pages, in /w/.chit." {
		t.Errorf("show = %q, %v", s, err)
	}
	if _, err := c.tool("show_page", json.RawMessage(`{"name":"missing.md"}`)); err == nil || !strings.Contains(err.Error(), "isn't in your pages folder, /w/.chit") {
		t.Errorf("missing: %v", err)
	}
	if s, err := c.tool("show_page", nil); err != nil || s != "Your pages folder is /w/.chit. Your pages: chart.html, report.md. The human sees report.md first." {
		t.Errorf("no name = %q, %v", s, err)
	}
	// More than the list holds: it says so.
	if s, err := c.tool("show_page", nil); err != nil || s != "Your pages folder is /w/.chit. Your pages: a.md, b.md. These are your newest 2 pages; 34 older ones aren't listed, but show_page takes any of them by name." {
		t.Errorf("more = %q, %v", s, err)
	}
}

func TestMCPReadPageEvents(t *testing.T) {
	var seen []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI())
		if r.URL.Query().Get("page") == "none.html" {
			w.Write([]byte(`{"events":[],"more":0}`))
			return
		}
		w.Write([]byte(`{"events":[{"id":7,"page":"form.html","name":"submit","data":{"choice":"B"},"woke":true,"created_at":1796800000000},` +
			`{"id":8,"page":"form.html","name":"slider","data":null,"woke":false,"created_at":1796800060000}],"more":3}`))
	}))
	defer hub.Close()
	c := &agentClient{hub: hub.URL, token: "t", http: hub.Client()}
	s, err := c.tool("read_page_events", json.RawMessage(`{"page":"form.html","since":5,"limit":2}`))
	if err != nil || !strings.Contains(s, `#7 `) || !strings.Contains(s, `form.html: submit {"choice":"B"} (woke you)`) ||
		!strings.Contains(s, "form.html: slider\n") || !strings.HasSuffix(s, "(3 more: call again)") {
		t.Errorf("events = %q, %v", s, err)
	}
	if want := "/api/agent/page-events?limit=2&page=form.html&since=5"; seen[0] != want {
		t.Errorf("hub saw %q, want %q", seen[0], want)
	}
	if s, _ := c.tool("read_page_events", json.RawMessage(`{"page":"none.html"}`)); s != "No new interactions on your pages." {
		t.Errorf("none = %q", s)
	}
}

// upgradable is a runtime whose version and models change, as when the human
// upgrades it.
type upgradable struct {
	mu        sync.Mutex
	version   string
	models    []string // what it would say now
	cached    []string // what its settings say, until ForgetModels
	loaded    bool
	forgotten int
}

func (u *upgradable) Name() string  { return "fake" }
func (u *upgradable) Title() string { return "Fake" }
func (u *upgradable) Version() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.version
}
func (u *upgradable) Settings() []Setting {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.loaded {
		u.cached, u.loaded = u.models, true
	}
	return []Setting{{Key: "model", Type: "select", Options: u.cached}}
}
func (u *upgradable) ForgetModels() {
	u.mu.Lock()
	u.loaded = false
	u.forgotten++
	u.mu.Unlock()
}
func (u *upgradable) Sessions(string, int) ([]SessionInfo, int) { return nil, 0 }
func (u *upgradable) Start(AgentSpec, Events) (Process, error) {
	return nil, errors.New("not here")
}

// An upgraded runtime shows without restarting the host: its new version, and
// its new models.
func TestCheckRuntimes(t *testing.T) {
	u := &upgradable{version: "1.0", models: []string{"m1"}}
	saved := runtimes
	runtimes = map[string]Runtime{"fake": u}
	defer func() { runtimes = saved }()
	h := testHost(t)
	var hello struct {
		Runtimes []runtimeInfo
	}
	json.Unmarshal(h.hello(), &hello)
	if len(hello.Runtimes) != 1 || hello.Runtimes[0].Version != "1.0" {
		t.Fatalf("hello's runtimes: %+v", hello.Runtimes)
	}

	// Nothing changed: nothing to tell.
	h.checkRuntimes()
	select {
	case b := <-h.out:
		t.Fatalf("sent %s with nothing changed", b)
	default:
	}

	// Upgraded, with a new model.
	u.mu.Lock()
	u.version, u.models = "1.1", []string{"m1", "m2"}
	u.mu.Unlock()
	h.checkRuntimes()
	m := next(t, h, "runtimes")
	b, _ := json.Marshal(m["runtimes"])
	if !strings.Contains(string(b), `"version":"1.1"`) || !strings.Contains(string(b), `"m2"`) || u.forgotten != 1 {
		t.Errorf("after an upgrade: %s (models forgotten %d times)", b, u.forgotten)
	}
	h.checkRuntimes()
	select {
	case b := <-h.out:
		t.Fatalf("sent %s again", b)
	default:
	}

	// Uninstalled: it's gone from the list.
	u.mu.Lock()
	u.version = ""
	u.mu.Unlock()
	h.checkRuntimes()
	if m := next(t, h, "runtimes"); fmt.Sprint(m["runtimes"]) != "[]" {
		t.Errorf("after removing it: %v", m["runtimes"])
	}
}

// list_agents gives the hub's words, with statuses (and one agent, named);
// set_status sets and clears the agent's status.
func TestMCPStatus(t *testing.T) {
	var mu sync.Mutex
	var got []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		mu.Unlock()
		switch r.URL.Path {
		case "/api/agent/agents":
			if r.URL.Query().Get("format") != "text" {
				w.WriteHeader(400)
				return
			}
			if n := r.URL.Query().Get("name"); n != "" {
				w.Write([]byte(`{"text":"` + n + `: claude on jet, in /w (idle)\nIts status, set just now:\nreviewer for the parser"}`))
				return
			}
			w.Write([]byte(`{"text":"builder: claude on jet, in /w (idle)\n  status: reviewer for the parser"}`))
		case "/api/agent/status":
			var in struct{ Text string }
			json.Unmarshal(b, &in)
			fmt.Fprintf(w, `{"ok":true,"length":%d}`, len(in.Text))
		}
	}))
	defer hub.Close()
	c := &agentClient{hub: hub.URL, token: "chit_agent_t", http: hub.Client()}
	call := func(name, args string) string {
		t.Helper()
		s, err := c.tool(name, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return s
	}
	if s := call("list_agents", `{}`); s != "builder: claude on jet, in /w (idle)\n  status: reviewer for the parser" {
		t.Errorf("list_agents = %q", s)
	}
	if s := call("list_agents", `{"name":"builder"}`); !strings.HasSuffix(s, "Its status, set just now:\nreviewer for the parser") {
		t.Errorf("list_agents builder = %q", s)
	}
	if s := call("set_status", `{"text":"hello"}`); s != "Your status is set (5 characters)." {
		t.Errorf("set_status = %q", s)
	}
	if s := call("set_status", `{"text":""}`); s != "Your status is cleared." {
		t.Errorf("set_status clear = %q", s)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(got, "GET /api/agent/agents?format=text&name=builder ") || !slices.Contains(got, `POST /api/agent/status {"text":"hello"}`) {
		t.Errorf("hub saw %q", got)
	}
}
