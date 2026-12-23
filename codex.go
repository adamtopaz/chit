package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// codexRuntime runs OpenAI's Codex CLI headless: one `codex app-server`
// process per running agent, driven with JSON-RPC messages, one per line, on
// its stdin and stdout. An agent's session is a Codex thread. Codex asks chit
// host to approve commands, file changes and MCP tool calls as requests of its
// own, and takes the model, reasoning effort, approval policy and sandbox with
// each turn, so those settings all change without a restart.
type codexRuntime struct{}

func (codexRuntime) Name() string  { return "codex" }
func (codexRuntime) Title() string { return "Codex" }

// codexCommand is the codex executable; CHIT_CODEX overrides it.
func codexCommand() string { return cmp.Or(os.Getenv("CHIT_CODEX"), "codex") }

func (codexRuntime) Version() string {
	out, err := exec.Command(codexCommand(), "--version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// codexModelList is what Codex says about its models: their names and the
// reasoning efforts they support.
type codexModelList struct {
	names    []string
	efforts  []string
	def      string            // the model Codex marks as its default
	defaults map[string]string // each model's own default effort
}

// codexModels caches the list. Asking takes a second, so it's done once, and
// again only after Codex is upgraded (ForgetModels).
var codexModels struct {
	mu     sync.Mutex
	loaded bool
	list   codexModelList
}

// codexDefaultEffort returns model's own default reasoning effort, if known.
func codexDefaultEffort(model string) string {
	return loadCodexModels().defaults[model]
}

func loadCodexModels() codexModelList {
	codexModels.mu.Lock()
	defer codexModels.mu.Unlock()
	if !codexModels.loaded {
		codexModels.list, codexModels.loaded = fetchCodexModels(), true
	}
	return codexModels.list
}

// ForgetModels drops the cached list, so it's asked for again.
func (codexRuntime) ForgetModels() {
	codexModels.mu.Lock()
	codexModels.loaded = false
	codexModels.mu.Unlock()
}

func fetchCodexModels() codexModelList {
	list := codexModelList{defaults: map[string]string{}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := startCodexClient(ctx, "")
	if err != nil {
		return list
	}
	defer c.close()
	var r struct {
		Data []struct {
			ID                        string
			Hidden                    bool
			IsDefault                 bool
			DefaultReasoningEffort    string
			SupportedReasoningEfforts []json.RawMessage
		}
	}
	if c.call(ctx, "model/list", map[string]any{"limit": 100}, &r) != nil {
		return list
	}
	seen := map[string]bool{}
	for _, m := range r.Data {
		list.defaults[m.ID] = m.DefaultReasoningEffort
		if m.IsDefault {
			list.def = m.ID
		}
		if m.Hidden {
			continue
		}
		list.names = append(list.names, m.ID)
		for _, e := range m.SupportedReasoningEfforts {
			// An effort is a string, or an object with reasoningEffort.
			var s string
			if json.Unmarshal(e, &s) != nil {
				var o struct{ ReasoningEffort string }
				json.Unmarshal(e, &o)
				s = o.ReasoningEffort
			}
			if s != "" && !seen[s] {
				seen[s] = true
				list.efforts = append(list.efforts, s)
			}
		}
	}
	return list
}

func (codexRuntime) Settings() []Setting {
	models := loadCodexModels()
	efforts := models.efforts
	if len(efforts) == 0 {
		efforts = []string{"low", "medium", "high", "xhigh"}
	}
	return []Setting{
		{Key: "model", Label: "Model", Type: "select", Options: append([]string{""}, models.names...),
			Custom: true, Live: true, Help: "Empty uses Codex's default: the model in your ~/.codex/config.toml, if it sets one."},
		{Key: "effort", Label: "Reasoning effort", Type: "select", Options: append([]string{""}, efforts...), Live: true,
			Help: "Not every model supports every effort. Empty uses Codex's default: model_reasoning_effort in your ~/.codex/config.toml, or else the model's own."},
		{Key: "approval_policy", Label: "Approval policy", Type: "select", Options: []string{"on-request", "untrusted", "never"}, Live: true,
			Help: "on-request: Codex asks you when it wants to go beyond the sandbox. untrusted: it asks before any command that isn't known to be safe. never: it never asks."},
		{Key: "reviewer", Label: "Approvals reviewed by", Type: "select", Options: []string{"user", "auto_review"}, Live: true,
			Help: "user: approvals come to you. auto_review: Codex's \"Approve for me\": a reviewer model approves or denies each request in your place, " +
				"and its decisions show in the agent's activity. It reviews only what the agent asks to do beyond the sandbox, so use it with the on-request approval policy."},
		{Key: "sandbox", Label: "Sandbox", Type: "select", Options: []string{"workspace-write", "read-only", "danger-full-access"}, Live: true,
			Help: "What commands may touch without asking: the agent's folder, nothing, or everything."},
		{Key: "network", Label: "Network access in the sandbox", Type: "select", Options: []string{"off", "on"}, Live: true,
			Help: "Whether sandboxed commands may use the network (workspace-write only)."},
		{Key: "instructions", Label: "Extra instructions", Type: "textarea", Help: "Added to Codex's developer instructions."},
	}
}

func (codexRuntime) Sessions(dir string, n int) ([]SessionInfo, int) {
	sessions := []SessionInfo{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := startCodexClient(ctx, dir)
	if err != nil {
		return sessions, 0
	}
	defer c.close()
	var r struct {
		Data []struct {
			ID, Name, Preview string
			UpdatedAt         int64
		}
		NextCursor *string
	}
	if c.call(ctx, "thread/list", map[string]any{"cwd": dir, "limit": n}, &r) != nil {
		return sessions, 0
	}
	for _, t := range r.Data {
		s := SessionInfo{ID: t.ID, Title: t.Name, Modified: time.Unix(t.UpdatedAt, 0), Recent: []string{}}
		if p := strings.Join(strings.Fields(t.Preview), " "); p != "" {
			who := "you"
			if from, rest, ok := chitDelivery(p); ok {
				who, p = from+" via chit", rest
			}
			s.Recent = append(s.Recent, who+": "+truncate(p, 120))
		}
		sessions = append(sessions, s)
	}
	total := len(sessions)
	if r.NextCursor != nil && *r.NextCursor != "" {
		total++ // at least one more
	}
	return sessions, total
}

// ---------- the JSON-RPC client ----------

// codexClient speaks JSON-RPC with a `codex app-server` process.
type codexClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *tailBuffer
	done   chan struct{}
	err    string

	wmu sync.Mutex

	mu      sync.Mutex
	seq     int
	waiting map[int]chan codexMessage

	// onMessage receives the server's requests and notifications.
	onMessage func(codexMessage)
}

// codexMessage is any JSON-RPC message: a request (ID and Method), a
// notification (Method), or a response (ID and Result or Error).
type codexMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// startCodexClient starts `codex app-server` in dir and initializes it.
func startCodexClient(ctx context.Context, dir string) (*codexClient, error) {
	return startCodexClientWith(ctx, dir, "", nil)
}

// startCodexClientWith starts codex app-server; for an agent, in its scope.
func startCodexClientWith(ctx context.Context, dir, agent string, onMessage func(codexMessage)) (*codexClient, error) {
	cmd := exec.Command(codexCommand(), "app-server")
	inScope(cmd, agent)
	cmd.Dir = dir
	// The agent gets none of chit's own settings.
	cmd.Env = envWithout(os.Environ(), "CHIT_")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	c := &codexClient{cmd: cmd, stdin: stdin, stderr: &tailBuffer{max: 4096}, done: make(chan struct{}),
		waiting: map[int]chan codexMessage{}, onMessage: onMessage}
	cmd.Stderr = c.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting codex: %w", err)
	}
	read := make(chan struct{})
	go func() {
		c.read(stdout)
		close(read)
	}()
	go func() {
		<-read
		if err := cmd.Wait(); err != nil {
			c.err = cmp.Or(strings.TrimSpace(c.stderr.String()), err.Error())
		}
		close(c.done)
	}()
	// The experimental API lists the terminals a thread's commands keep running.
	if err := c.call(ctx, "initialize", map[string]any{"clientInfo": map[string]any{"name": "chit", "title": "chit", "version": version},
		"capabilities": map[string]any{"experimentalApi": true}}, nil); err != nil {
		c.close()
		return nil, fmt.Errorf("codex app-server didn't start: %w", err)
	}
	if err := c.write(map[string]any{"method": "initialized"}); err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

func (c *codexClient) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

// call sends a request and waits for its response, decoding the result into out.
func (c *codexClient) call(ctx context.Context, method string, params, out any) error {
	c.mu.Lock()
	c.seq++
	id := c.seq
	ch := make(chan codexMessage, 1)
	c.waiting[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiting, id)
		c.mu.Unlock()
	}()
	if err := c.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return errors.New(m.Error.Message)
		}
		if out != nil {
			return json.Unmarshal(m.Result, out)
		}
		return nil
	case <-c.done:
		return fmt.Errorf("codex exited: %s", truncate(c.err, 500))
	case <-ctx.Done():
		return fmt.Errorf("codex didn't answer %s", method)
	}
}

// respond answers one of the server's requests.
func (c *codexClient) respond(id json.RawMessage, result any) error {
	return c.write(map[string]any{"id": id, "result": result})
}

func (c *codexClient) respondError(id json.RawMessage, msg string) error {
	return c.write(map[string]any{"id": id, "error": map[string]any{"code": -32601, "message": msg}})
}

func (c *codexClient) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var m codexMessage
			if json.Unmarshal(line, &m) == nil {
				c.dispatch(m)
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *codexClient) dispatch(m codexMessage) {
	if m.Method == "" && len(m.ID) > 0 { // a response
		var id int
		if json.Unmarshal(m.ID, &id) == nil {
			c.mu.Lock()
			ch := c.waiting[id]
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
		return
	}
	if c.onMessage != nil {
		c.onMessage(m)
	} else if len(m.ID) > 0 {
		c.respondError(m.ID, "chit doesn't handle "+m.Method)
	}
}

// close ends the process, waiting a little for it to finish.
func (c *codexClient) close() {
	c.wmu.Lock()
	c.stdin.Close()
	c.wmu.Unlock()
	select {
	case <-c.done:
	case <-time.After(10 * time.Second):
		c.cmd.Process.Kill()
		<-c.done
	}
}

// ---------- a running agent ----------

type codexProcess struct {
	c        *codexClient
	ev       Events
	thread   string
	settings map[string]string // as now, including live changes
	// Codex's configured defaults, which a turn gets when a setting is empty:
	// leaving the field out would keep whatever the thread last used.
	defModel, defEffort string

	mu        sync.Mutex
	turn      string       // the turn in progress, if any
	finished  string       // the last turn that completed
	starting  bool         // a turn/start is on its way
	queue     []codexInput // messages for the next turn
	model     string
	approvals map[string]codexApproval // pending, by approval ID
	files     map[string][]string      // paths of file changes, by item ID
	limits    [2]*codexWindow          // the account's primary and secondary limits, as last reported
	reached   bool                     // Codex says a limit is reached

	// What the agent is doing (see codexwork.go).
	todos     []Todo               // Codex's plan for the turn
	tasks     []Task               // commands and subagents that run on while Codex goes on
	cmds      map[string]*codexCmd // commands in progress on the agent's thread, by item ID
	unknown   map[string]string    // commands chit stopped waiting for, by item ID: their turn
	subs      map[string]*codexSub // subagents, by thread ID
	wakes     []string             // what finished, to tell Codex
	wakeNotes []string             // the same, for the human
	waking    bool                 // Codex is told in a moment
}

type codexApproval struct {
	id     json.RawMessage // the request's JSON-RPC ID
	method string
	params json.RawMessage
	thread string // the agent's thread, or a subagent's
}

func (codexRuntime) Start(spec AgentSpec, ev Events) (Process, error) {
	p := &codexProcess{ev: ev, settings: map[string]string{}, approvals: map[string]codexApproval{}, files: map[string][]string{},
		cmds: map[string]*codexCmd{}, unknown: map[string]string{}, subs: map[string]*codexSub{}}
	for k, v := range spec.Settings {
		p.settings[k] = v
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := startCodexClientWith(ctx, spec.Dir, spec.Name, p.handle)
	if err != nil {
		return nil, err
	}
	p.c = c
	var cr struct {
		Config struct {
			Model  string `json:"model"`
			Effort string `json:"model_reasoning_effort"`
		}
	}
	if c.call(ctx, "config/read", map[string]any{"cwd": spec.Dir}, &cr) == nil {
		p.defModel, p.defEffort = cr.Config.Model, cr.Config.Effort
	}

	params := map[string]any{"cwd": spec.Dir}
	if m := strings.TrimSpace(spec.Settings["model"]); m != "" {
		params["model"] = m
	}
	params["approvalPolicy"] = cmp.Or(spec.Settings["approval_policy"], "on-request")
	params["approvalsReviewer"] = cmp.Or(spec.Settings["reviewer"], "user")
	params["sandbox"] = cmp.Or(spec.Settings["sandbox"], "workspace-write")
	if instr := strings.TrimSpace(spec.Instructions + "\n\n" + spec.Settings["instructions"]); instr != "" {
		params["developerInstructions"] = instr
	}
	if cfg, err := codexMCPConfig(spec.MCPConfig); err != nil {
		c.close()
		return nil, err
	} else if cfg != nil {
		params["config"] = cfg
	}

	var r struct {
		Thread struct{ ID string }
		Model  string
	}
	err = errNoSession
	if spec.SessionID != "" {
		resume := map[string]any{"threadId": spec.SessionID}
		for k, v := range params {
			resume[k] = v
		}
		if err = c.call(ctx, "thread/resume", resume, &r); err != nil {
			ev.Output("error", fmt.Sprintf("Codex couldn't resume session %s (%v), so this agent starts a new session.", spec.SessionID, err))
		}
	}
	if err != nil {
		if err := c.call(ctx, "thread/start", params, &r); err != nil {
			c.close()
			return nil, fmt.Errorf("codex couldn't start a session: %w", err)
		}
	}
	p.mu.Lock()
	p.thread, p.model = r.Thread.ID, r.Model
	p.mu.Unlock()
	if r.Model != "" {
		ev.Model(r.Model)
	}
	ev.Status("idle", p.thread)
	go p.fetchLimits()
	go func() {
		// Its commands and subagents end with it.
		<-c.done
		p.mu.Lock()
		had := len(p.tasks) > 0
		p.tasks, p.cmds, p.unknown, p.subs = nil, map[string]*codexCmd{}, map[string]string{}, map[string]*codexSub{}
		p.wakes, p.wakeNotes = nil, nil
		p.mu.Unlock()
		if had {
			p.sendLive()
		}
	}()
	return p, nil
}

var errNoSession = errors.New("no session to resume")

// codexMCPConfig turns the MCP configuration chit writes for an agent (the
// format Claude Code reads) into Codex's config overrides. They go to Codex
// over its stdin, so the agent's token never shows in a command line.
func codexMCPConfig(path string) (map[string]any, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	servers := map[string]any{}
	for name, s := range f.MCPServers {
		// chit's own tools need no approval. Without saying so, Codex asks
		// about each call to them: a review that takes seconds, and with
		// the auto_review reviewer, a call to its reviewer model (issue #9).
		// They get a minute to start, not Codex's 10 seconds: on a machine
		// under heavy load, a session would otherwise go without them
		// (issue #15).
		servers[name] = map[string]any{"command": s.Command, "args": s.Args, "env": s.Env, "default_tools_approval_mode": "approve", "startup_timeout_sec": 60}
	}
	return map[string]any{"mcp_servers": servers}, nil
}

func (p *codexProcess) Done() <-chan struct{} { return p.c.done }
func (p *codexProcess) Err() string           { return p.c.err }
func (p *codexProcess) Stop()                 { p.c.close() }

// Send starts a turn with text, or queues it for the next turn if one is in
// progress.
// codexInput is a message for a turn: text, and images to see.
type codexInput struct {
	text   string
	images []string
}

// items is the input of a turn: the text, then each image, by its path.
func (in codexInput) items() []any {
	items := []any{map[string]any{"type": "text", "text": in.text}}
	for _, path := range in.images {
		if t, _ := modelImage(path); t != "" {
			items = append(items, map[string]any{"type": "localImage", "path": path})
		}
	}
	return items
}

func (p *codexProcess) Send(text string, images []string) error {
	in := codexInput{text, images}
	p.mu.Lock()
	if p.turn != "" || p.starting {
		p.queue = append(p.queue, in)
		p.mu.Unlock()
		return nil
	}
	p.starting = true
	p.mu.Unlock()
	return p.startTurn(in)
}

func (p *codexProcess) startTurn(in codexInput) error {
	p.mu.Lock()
	params := map[string]any{
		"threadId":          p.thread,
		"input":             in.items(),
		"approvalPolicy":    cmp.Or(p.settings["approval_policy"], "on-request"),
		"approvalsReviewer": cmp.Or(p.settings["reviewer"], "user"),
		"sandboxPolicy":     codexSandboxPolicy(p.settings),
	}
	// Every turn names its model and effort: a turn without them keeps what
	// the thread last used, so clearing a setting wouldn't go back to the
	// default.
	model := cmp.Or(strings.TrimSpace(p.settings["model"]), p.defModel)
	if model == "" {
		model = loadCodexModels().def
	}
	if model != "" {
		params["model"] = model
	}
	effort := strings.TrimSpace(p.settings["effort"])
	if effort == "" {
		effort = p.defEffort
		if effort == "" {
			effort = codexDefaultEffort(model)
		}
	}
	if effort != "" {
		params["effort"] = effort
	}
	changed := model != "" && model != p.model
	if changed {
		p.model = model
	}
	p.mu.Unlock()
	if changed {
		p.ev.Model(model)
	}
	p.ev.Status("working", p.thread)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var r struct{ Turn struct{ ID string } }
	err := p.c.call(ctx, "turn/start", params, &r)
	p.mu.Lock()
	p.starting = false
	// A quick turn may have completed before its turn/start answer arrived.
	if err == nil && p.turn == "" && r.Turn.ID != p.finished {
		p.turn = r.Turn.ID
	}
	p.mu.Unlock()
	if err != nil {
		p.ev.Output("error", "Codex didn't start the turn: "+err.Error())
		p.rest()
	}
	return nil
}

// codexSandboxPolicy builds a turn's sandbox from the settings.
func codexSandboxPolicy(s map[string]string) map[string]any {
	switch s["sandbox"] {
	case "read-only":
		return map[string]any{"type": "readOnly"}
	case "danger-full-access":
		return map[string]any{"type": "dangerFullAccess"}
	}
	return map[string]any{"type": "workspaceWrite", "networkAccess": s["network"] == "on"}
}

func (p *codexProcess) Interrupt() error {
	p.mu.Lock()
	turn := p.turn
	p.mu.Unlock()
	if turn == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return p.c.call(ctx, "turn/interrupt", map[string]any{"threadId": p.thread, "turnId": turn}, nil)
}

// SetLive changes a setting for the next turn; Codex takes them with each turn.
func (p *codexProcess) SetLive(key, value string) error {
	switch key {
	case "model", "effort", "approval_policy", "reviewer", "sandbox", "network":
		p.mu.Lock()
		p.settings[key] = value
		p.mu.Unlock()
		return nil
	}
	return fmt.Errorf("%s can't change while codex runs", key)
}

// fetchLimits reads the account's usage limits, as Codex's /status shows
// them; notifications bring changes after that.
func (p *codexProcess) fetchLimits() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var r struct{ RateLimits json.RawMessage }
	if p.c.call(ctx, "account/rateLimits/read", map[string]any{}, &r) == nil {
		p.rateLimits(r.RateLimits)
	}
}

// codexWindow is one of Codex's rate-limit windows.
type codexWindow struct {
	UsedPercent        float64
	WindowDurationMins int64
	ResetsAt           int64
}

// rateLimits reads a snapshot of Codex's limits: a primary and a secondary
// window (5-hour and weekly, on ChatGPT plans), merged into what came before,
// as updates may carry only some of it.
func (p *codexProcess) rateLimits(raw json.RawMessage) {
	var s struct {
		Primary, Secondary   *codexWindow
		RateLimitReachedType *string
	}
	if json.Unmarshal(raw, &s) != nil {
		return
	}
	p.mu.Lock()
	if s.Primary != nil {
		p.limits[0] = s.Primary
	}
	if s.Secondary != nil {
		p.limits[1] = s.Secondary
	}
	p.reached = s.RateLimitReachedType != nil && *s.RateLimitReachedType != ""
	limits := codexLimits(p.limits, p.reached)
	p.mu.Unlock()
	if len(limits) > 0 {
		p.ev.Usage(Usage{Limits: limits})
	}
}

// codexLimits describes Codex's windows as limits.
func codexLimits(windows [2]*codexWindow, reached bool) []Limit {
	var limits []Limit
	for _, w := range windows {
		if w == nil {
			continue
		}
		limits = append(limits, Limit{Name: codexWindowName(w.WindowDurationMins), UsedPercent: w.UsedPercent, ResetsAt: w.ResetsAt,
			Blocked: reached && w.UsedPercent >= 100})
	}
	return limits
}

// ProbeLimits finds the account Codex is signed in to on this machine, and
// its usage limits, from a short-lived app-server, starting no turn.
func (codexRuntime) ProbeLimits(ctx context.Context) (AccountLimits, error) {
	out := AccountLimits{Runtime: "codex"}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, err := startCodexClient(ctx, "")
	if err != nil {
		return out, err
	}
	defer c.close()
	var acct struct {
		Account struct {
			Email    string
			PlanType string
		}
	}
	if err := c.call(ctx, "account/read", map[string]any{}, &acct); err != nil {
		return out, err
	}
	out.Account, out.Plan = acct.Account.Email, acct.Account.PlanType
	var r struct {
		RateLimits struct {
			Primary, Secondary   *codexWindow
			RateLimitReachedType *string
		}
	}
	if err := c.call(ctx, "account/rateLimits/read", map[string]any{}, &r); err != nil {
		return out, err
	}
	reached := r.RateLimits.RateLimitReachedType != nil && *r.RateLimits.RateLimitReachedType != ""
	out.Limits = codexLimits([2]*codexWindow{r.RateLimits.Primary, r.RateLimits.Secondary}, reached)
	return out, nil
}

func codexWindowName(mins int64) string {
	switch {
	case mins == 300:
		return "5-hour"
	case mins == 10080:
		return "Weekly"
	case mins > 0 && mins%1440 == 0:
		return fmt.Sprintf("%d-day", mins/1440)
	case mins > 0 && mins%60 == 0:
		return fmt.Sprintf("%d-hour", mins/60)
	}
	return "Usage"
}

// limitReached is the window that stops requests: the one used up, or the
// one that resets last.
func (p *codexProcess) limitReached() *codexWindow {
	p.mu.Lock()
	defer p.mu.Unlock()
	var found *codexWindow
	for _, w := range p.limits {
		if w != nil && (found == nil || w.UsedPercent >= 100 && found.UsedPercent < 100 || w.UsedPercent >= 100 == (found.UsedPercent >= 100) && w.ResetsAt > found.ResetsAt) {
			found = w
		}
	}
	return found
}

// Steer adds a message to the turn under way. If there's none, or it ended
// as the message arrived, Codex refuses it, and the message waits for the
// next turn.
func (p *codexProcess) Steer(text, tag string, images []string) error {
	p.mu.Lock()
	turn := p.turn
	p.mu.Unlock()
	if turn == "" {
		return errNoTurn
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return p.c.call(ctx, "turn/steer", map[string]any{"threadId": p.thread, "expectedTurnId": turn,
		"input": codexInput{text, images}.items()}, nil)
}

func (p *codexProcess) Answer(id string, a Answer) error {
	allow, note := a.Allow, a.Note
	p.mu.Lock()
	ap, ok := p.approvals[id]
	delete(p.approvals, id)
	turn := p.turn
	if s := p.subs[ap.thread]; s != nil {
		turn = s.childTurn
	}
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("no pending approval %s", id)
	}
	var result any
	switch ap.method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		decision := "decline"
		switch {
		case allow && a.Session:
			decision = "acceptForSession"
		case allow:
			decision = "accept"
		}
		result = map[string]any{"decision": decision}
	case "item/permissions/requestApproval":
		var r struct{ Permissions json.RawMessage }
		json.Unmarshal(ap.params, &r)
		if allow {
			result = map[string]any{"permissions": r.Permissions, "scope": map[bool]string{true: "session", false: "turn"}[a.Session]}
		} else {
			result = map[string]any{"permissions": map[string]any{}}
		}
	case "item/tool/requestUserInput":
		// Unanswered questions get no answers; a note goes to the turn below.
		answers := map[string]any{}
		if allow {
			for q, as := range a.Answers {
				answers[q] = map[string]any{"answers": as}
			}
		}
		result = map[string]any{"answers": answers}
	case "mcpServer/elicitation/request":
		result = map[string]any{"action": map[bool]string{true: "accept", false: "decline"}[allow]}
	default:
		return fmt.Errorf("unknown approval %s", ap.method)
	}
	if err := p.c.respond(ap.id, result); err != nil {
		return err
	}
	// Codex has no place for a note with a decision; tell it in the turn.
	if note := strings.TrimSpace(note); note != "" && turn != "" {
		question := ap.method == "item/tool/requestUserInput"
		said := "The human denied that, and said:"
		switch {
		case question && allow:
			said = "With their answers, the human said:"
		case question:
			said = "The human didn't answer your questions, and said:"
		case allow:
			said = "The human allowed that, and said:"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		p.c.call(ctx, "turn/steer", map[string]any{"threadId": cmp.Or(ap.thread, p.thread), "expectedTurnId": turn,
			"input": []any{map[string]any{"type": "text", "text": "[chit] " + said + "\n" + note}}}, nil)
	}
	p.mu.Lock()
	status := p.restingStatus()
	if len(p.approvals) > 0 {
		status = "approval"
	}
	p.mu.Unlock()
	p.ev.Status(status, p.thread)
	return nil
}

// handle receives Codex's requests and notifications.
func (p *codexProcess) handle(m codexMessage) {
	if len(m.ID) > 0 {
		p.request(m)
		return
	}
	// Subagents run in threads of their own, on the same connection.
	var on struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
	}
	json.Unmarshal(m.Params, &on)
	p.mu.Lock()
	mine := p.thread
	p.mu.Unlock()
	if on.ThreadID != "" && on.ThreadID != mine {
		p.childEvent(on.ThreadID, m)
		return
	}
	switch m.Method {
	case "turn/started":
		var n struct{ Turn struct{ ID string } }
		json.Unmarshal(m.Params, &n)
		p.mu.Lock()
		p.turn = n.Turn.ID
		// Tasks that ended before this turn are done with.
		var running []Task
		for _, t := range p.tasks {
			if t.Status == "running" {
				running = append(running, t)
			}
		}
		dropped := len(running) != len(p.tasks)
		p.tasks = running
		p.mu.Unlock()
		p.ev.Status("working", p.thread)
		if dropped {
			p.sendLive()
		}
	case "turn/completed":
		var n struct {
			Turn struct {
				ID, Status string
				Error      *struct {
					Message        string
					CodexErrorInfo json.RawMessage
				}
			}
		}
		json.Unmarshal(m.Params, &n)
		switch {
		case n.Turn.Status == "interrupted":
			p.ev.Output("error", "Interrupted.")
		case n.Turn.Status == "failed" && n.Turn.Error != nil && strings.Contains(strings.ToLower(string(n.Turn.Error.CodexErrorInfo)), "usagelimit"):
			// A usage limit, not a fault: say until when, if Codex said.
			w := p.limitReached()
			name, until := "usage", int64(0)
			if w != nil {
				name, until = codexWindowName(w.WindowDurationMins), w.ResetsAt
			}
			p.ev.Notice("limit", fmt.Sprintf("Codex's %s limit is reached.", name), until)
		case n.Turn.Status == "failed":
			msg := "the turn failed"
			if n.Turn.Error != nil && n.Turn.Error.Message != "" {
				msg = n.Turn.Error.Message
			}
			p.ev.Output("error", msg)
		}
		p.mu.Lock()
		p.turn, p.finished = "", n.Turn.ID
		// The turn's questions are over; a subagent's may not be.
		for id, ap := range p.approvals {
			if p.subs[ap.thread] == nil {
				delete(p.approvals, id)
			}
		}
		var next *codexInput
		if len(p.queue) > 0 {
			next = &codexInput{}
			var texts []string
			for _, q := range p.queue {
				texts = append(texts, q.text)
				next.images = append(next.images, q.images...)
			}
			next.text = strings.Join(texts, "\n\n")
			p.queue = nil
			p.starting = true
		} else {
			// A quick turn can complete before the answer to its turn/start
			// arrives: no turn is starting now.
			p.starting = false
		}
		p.mu.Unlock()
		// Commands still running run on in the background.
		p.turnOver()
		if next != nil {
			go p.startTurn(*next)
		} else {
			p.rest()
		}
	case "item/started":
		var n struct{ Item json.RawMessage }
		json.Unmarshal(m.Params, &n)
		if s := p.describeItem(n.Item); s != "" {
			p.ev.Output("tool", s)
		}
		var it codexItem
		json.Unmarshal(n.Item, &it)
		p.itemStarted(it, on.TurnID)
	case "item/completed":
		var n struct{ Item json.RawMessage }
		json.Unmarshal(m.Params, &n)
		var it codexItem
		json.Unmarshal(n.Item, &it)
		switch it.Type {
		case "agentMessage":
			if strings.TrimSpace(it.Text) != "" {
				p.ev.Output("text", it.Text)
			}
			p.asyncQuestions(it)
		case "commandExecution":
			p.commandDone(it)
		default:
			p.subagentItem(it, on.TurnID)
		}
	case "item/commandExecution/terminalInteraction":
		// Codex writes to, or reads from, a command it left running.
		var n struct {
			ItemID string `json:"itemId"`
		}
		json.Unmarshal(m.Params, &n)
		p.mu.Lock()
		c := p.cmds[n.ItemID]
		shown := c != nil && !c.shown
		if shown {
			p.showCmd(n.ItemID, c)
		}
		p.mu.Unlock()
		if shown {
			p.sendLive()
		}
	case "item/autoApprovalReview/completed":
		// Codex's reviewer decided a request in the human's place.
		var n struct {
			Review struct{ Status, RiskLevel, Rationale string }
			Action struct {
				Type, Command string
				Path          string
			}
		}
		json.Unmarshal(m.Params, &n)
		what := n.Action.Type
		switch {
		case n.Action.Command != "":
			what = unwrapShell(n.Action.Command)
		case n.Action.Path != "":
			what = n.Action.Type + " " + n.Action.Path
		}
		risk := ""
		if n.Review.RiskLevel != "" {
			risk = " (" + n.Review.RiskLevel + " risk)"
		}
		line := fmt.Sprintf("Auto-review %s%s: %s", n.Review.Status, risk, truncate(what, 200))
		if n.Review.Rationale != "" {
			line += ". " + truncate(n.Review.Rationale, 300)
		}
		if n.Review.Status == "approved" {
			p.ev.Output("tool", line)
		} else {
			p.ev.Output("error", line)
		}
	case "model/rerouted":
		var n struct{ ToModel string }
		json.Unmarshal(m.Params, &n)
		if n.ToModel != "" {
			p.mu.Lock()
			p.model = n.ToModel
			p.mu.Unlock()
			p.ev.Model(n.ToModel)
		}
	case "turn/plan/updated":
		// Codex's plan for the turn: its todo list.
		var n struct {
			Plan []struct{ Step, Status string }
		}
		json.Unmarshal(m.Params, &n)
		var todos []Todo
		for _, s := range n.Plan {
			status := map[string]string{"inProgress": "in_progress", "in_progress": "in_progress", "completed": "completed"}[s.Status]
			todos = append(todos, Todo{Text: truncate(s.Step, 200), Status: cmp.Or(status, "pending")})
		}
		p.mu.Lock()
		p.todos = todos
		p.mu.Unlock()
		p.sendLive()
	case "account/rateLimits/updated":
		var n struct{ RateLimits json.RawMessage }
		json.Unmarshal(m.Params, &n)
		p.rateLimits(n.RateLimits)
	case "thread/tokenUsage/updated":
		// How much of the model's context the conversation takes: the tokens
		// of the last request, input and output.
		var n struct {
			TokenUsage struct {
				Last struct {
					TotalTokens int64
				}
				ModelContextWindow int64
			}
		}
		json.Unmarshal(m.Params, &n)
		if u := n.TokenUsage; u.ModelContextWindow > 0 {
			p.ev.Usage(Usage{Context: &ContextUsage{Used: u.Last.TotalTokens, Max: u.ModelContextWindow}})
		}
	case "error":
		var n struct {
			Error     struct{ Message string }
			WillRetry bool
		}
		json.Unmarshal(m.Params, &n)
		if !n.WillRetry && n.Error.Message != "" {
			p.ev.Output("error", n.Error.Message)
		}
	}
}

// asyncQuestions passes on the questions an agent message asks without
// waiting (request_user_input_async): the human gets a question card, whose
// answers the hub sends the agent as a message.
func (p *codexProcess) asyncQuestions(it codexItem) {
	var qs []Question
	for i, q := range it.Questions {
		if strings.TrimSpace(q.Title) == "" {
			continue
		}
		var opts []Option
		for _, o := range q.Options {
			if strings.TrimSpace(o) != "" {
				opts = append(opts, Option{Label: o})
			}
		}
		qs = append(qs, Question{ID: strconv.Itoa(i), Question: q.Title, Options: opts, Other: true})
	}
	if len(qs) == 0 {
		return
	}
	in, _ := json.Marshal(map[string]any{"questions": it.Questions})
	p.ev.Approval(ApprovalRequest{ID: "async-" + it.ID, Tool: "Questions", Input: in, Kind: "question", Questions: qs, Async: true})
}

// describeItem describes, on one line, a tool the agent started to use, or
// returns "" for anything else.
func (p *codexProcess) describeItem(raw json.RawMessage) string {
	var it struct {
		Type, ID, Command, Server, Tool, Query, Prompt, Path string
		Kind, AgentPath                                      string
		Arguments                                            json.RawMessage
		Changes                                              []struct{ Path string }
	}
	json.Unmarshal(raw, &it)
	switch it.Type {
	case "commandExecution":
		return "Shell: " + truncate(unwrapShell(it.Command), 200)
	case "fileChange":
		var paths []string
		for _, c := range it.Changes {
			paths = append(paths, c.Path)
		}
		p.mu.Lock()
		p.files[it.ID] = paths
		p.mu.Unlock()
		return "Edit: " + truncate(strings.Join(paths, ", "), 200)
	case "mcpToolCall":
		return fmt.Sprintf("%s.%s %s", it.Server, it.Tool, truncate(string(it.Arguments), 200))
	case "dynamicToolCall":
		return it.Tool + " " + truncate(string(it.Arguments), 200)
	case "webSearch":
		return "WebSearch: " + truncate(it.Query, 200)
	case "collabAgentToolCall":
		what, ok := map[string]string{"wait": "Wait for subagents", "sendInput": "Message subagent", "sendMessage": "Message subagent",
			"followupTask": "Message subagent", "resumeAgent": "Resume subagent", "closeAgent": "Close subagent",
			"interruptAgent": "Interrupt subagent", "listAgents": "List subagents"}[it.Tool]
		if !ok {
			what = "Subagent"
		}
		if prompt := oneLine(it.Prompt); prompt != "" {
			what += ": " + truncate(prompt, 200)
		}
		return what
	case "subAgentActivity":
		if it.Kind == "started" {
			return "Subagent: " + path.Base(it.AgentPath)
		}
	case "imageView":
		return "View image: " + it.Path
	}
	return ""
}

// shellWrapper matches how Codex runs commands: through a login shell.
var shellWrapper = regexp.MustCompile(`^\S*/(?:ba|z)?sh -lc (.*)$`)

// unwrapShell returns the command a shell wrapper runs, for showing.
func unwrapShell(cmd string) string {
	m := shellWrapper.FindStringSubmatch(cmd)
	if m == nil {
		return cmd
	}
	s := m[1]
	if len(s) >= 2 && (s[0] == '\'' || s[0] == '"') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
		if m[1][0] == '\'' {
			s = strings.ReplaceAll(s, `'\''`, `'`)
		}
	}
	return s
}

// request handles a request from Codex: approvals go to the human, chit's own
// MCP tools are approved at once, and anything chit can't answer is refused.
func (p *codexProcess) request(m codexMessage) {
	id := "codex-" + strings.Trim(string(m.ID), `"`)
	ask := func(r ApprovalRequest) {
		r.ID = id
		var on struct{ ThreadID string }
		json.Unmarshal(m.Params, &on)
		p.mu.Lock()
		p.approvals[id] = codexApproval{id: m.ID, method: m.Method, params: m.Params, thread: on.ThreadID}
		// A subagent's request says which.
		if t := p.task(on.ThreadID); t != nil && t.Kind == "agent" {
			var in map[string]any
			if json.Unmarshal(r.Input, &in) == nil && in != nil {
				in["subagent"] = t.Description
				r.Input, _ = json.Marshal(in)
			}
		}
		p.mu.Unlock()
		p.ev.Approval(r)
		p.ev.Status("approval", p.thread)
	}
	approve := func(tool string, input any) {
		b, _ := json.Marshal(input)
		// Commands, file changes and permissions may be allowed for the rest
		// of the session.
		ask(ApprovalRequest{Tool: tool, Input: b, Kind: "tool", Session: m.Method != "mcpServer/elicitation/request"})
	}
	switch m.Method {
	case "item/commandExecution/requestApproval":
		var r struct {
			Command, Cwd, Reason string
		}
		json.Unmarshal(m.Params, &r)
		in := map[string]any{"command": unwrapShell(r.Command), "cwd": r.Cwd}
		if r.Reason != "" {
			in["reason"] = r.Reason
		}
		approve("Shell", in)
	case "item/fileChange/requestApproval":
		var r struct {
			ItemID, Reason, GrantRoot string
		}
		json.Unmarshal(m.Params, &r)
		p.mu.Lock()
		paths := p.files[r.ItemID]
		p.mu.Unlock()
		in := map[string]any{"files": paths}
		if r.Reason != "" {
			in["reason"] = r.Reason
		}
		if r.GrantRoot != "" {
			in["grant_root"] = r.GrantRoot
		}
		approve("Edit files", in)
	case "item/permissions/requestApproval":
		var r struct {
			Reason      string
			Permissions json.RawMessage
		}
		json.Unmarshal(m.Params, &r)
		approve("Permissions", map[string]any{"permissions": r.Permissions, "reason": r.Reason})
	case "mcpServer/elicitation/request":
		var r struct {
			ServerName, Message, Mode, URL string
		}
		json.Unmarshal(m.Params, &r)
		if r.ServerName == "chit" {
			p.c.respond(m.ID, map[string]any{"action": "accept"}) // chit's tools need no approval
			return
		}
		in := map[string]any{"message": r.Message}
		if r.URL != "" {
			in["url"] = r.URL
		}
		approve("MCP "+r.ServerName, in)
	case "item/tool/requestUserInput":
		var r struct {
			Questions []struct {
				ID, Header, Question string
				IsOther, IsSecret    bool
				Options              []Option
			}
		}
		json.Unmarshal(m.Params, &r)
		var qs []Question
		for _, q := range r.Questions {
			// A question without options takes a written answer.
			qs = append(qs, Question{ID: q.ID, Header: q.Header, Question: q.Question, Options: q.Options,
				Other: q.IsOther || len(q.Options) == 0, Secret: q.IsSecret})
		}
		in, _ := json.Marshal(map[string]any{"questions": r.Questions})
		ask(ApprovalRequest{Tool: "Questions", Input: in, Kind: "question", Questions: qs})
	default:
		p.c.respondError(m.ID, "chit doesn't handle "+m.Method)
	}
}
